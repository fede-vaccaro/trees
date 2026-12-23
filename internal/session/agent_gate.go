package session

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// gateConfig is the per-review-session config read by gate.js.
type gateConfig struct {
	DocumentPath string   `json:"documentPath"`
	AllowedRoots []string `json:"allowedRoots"`
}

// gateSource is the fail-closed tool_call extension shared by pi and omp.
const gateSource = `import fs from "node:fs";
import path from "node:path";

const RAW = process.env.TREES_AGENT_GATE_CONFIG || "";
const CONFIG = RAW
	? JSON.parse(RAW.trimStart().startsWith("{") ? RAW : fs.readFileSync(RAW, "utf8"))
	: { documentPath: "", allowedRoots: [] };
const ALLOWED_ROOTS = (CONFIG.allowedRoots || []).map((r) => resolvePath(r, "/"));

function resolvePath(p, cwd) {
	if (!p) return "";
	const abs = path.resolve(cwd || "/", p);
	try {
		return fs.realpathSync(abs);
	} catch (_) {
		return abs;
	}
}

function inside(p) {
	if (!p) return false;
	for (const root of ALLOWED_ROOTS) {
		if (root && (p === root || p.startsWith(root + path.sep))) return true;
	}
	return false;
}

function isDoc(p) {
	const doc = resolvePath(CONFIG.documentPath, "/");
	return doc !== "" && p === doc;
}

function checkToolCall(ctx) {
	const tool = ctx && ctx.toolName;
	const input = (ctx && ctx.input) || {};
	const cwd = (ctx && ctx.cwd) || process.cwd();
	if (["read", "grep", "glob", "find", "ls"].includes(tool)) {
		let p = cwd;
		if (input.path !== undefined && input.path !== null && input.path !== "") {
			if (typeof input.path !== "string") {
				return { block: true, reason: "outside allowed repositories" };
			}
			p = input.path;
		}
		if (!inside(resolvePath(p, cwd))) {
			return { block: true, reason: "outside allowed repositories" };
		}
		return undefined;
	}
	if (tool === "write") {
		if (typeof input.path !== "string" || !isDoc(resolvePath(input.path, cwd))) {
			return { block: true, reason: "edits are limited to the review document" };
		}
		return undefined;
	}
	if (tool === "edit") {
		const targets = [];
		if (typeof input.path === "string" && input.path !== "") {
			targets.push(input.path);
		}
		if (typeof input.input === "string") {
			const marker = "@@" + ":open";
			for (const line of input.input.split(/\r?\n/)) {
				const trimmed = line.trim();
				if (trimmed.startsWith(marker + " ") || trimmed.startsWith(marker + "\t")) {
					targets.push(trimmed.slice(marker.length).trim());
				}
			}
		}
		if (targets.length === 0) {
			return { block: true, reason: "edits are limited to the review document" };
		}
		for (const t of targets) {
			if (!isDoc(resolvePath(t, cwd))) {
				return { block: true, reason: "edits are limited to the review document" };
			}
		}
		return undefined;
	}
	return { block: true, reason: "tool is not allowed" };
}

export default function (pi) {
	pi.on("tool_call", (event, ctx) => checkToolCall({
		toolName: event.toolName,
		input: event.input,
		cwd: ctx && ctx.cwd,
	}));
}
`

// gateHash returns the hash of the generated gate source.
func gateHash() string {
	sum := sha256.Sum256([]byte(gateSource))
	return hex.EncodeToString(sum[:])
}

// writeGateExtension writes the fail-closed tool_call gate at
// <dataDir>/agents/gate/gate.js when missing or different.
func writeGateExtension(dataDir string) (string, error) {
	if dataDir == "" {
		return "", errors.New("empty data directory")
	}
	dir := filepath.Join(dataDir, "agents", "gate")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	pkg := filepath.Join(dir, "package.json")
	if existing, err := os.ReadFile(pkg); err != nil || string(existing) != "{\"type\":\"module\"}\n" {
		if err := os.WriteFile(pkg, []byte("{\"type\":\"module\"}\n"), 0o644); err != nil {
			return "", err
		}
	}
	path := filepath.Join(dir, "gate.js")
	if existing, err := os.ReadFile(path); err == nil && string(existing) == gateSource {
		return path, nil
	}
	if err := os.WriteFile(path, []byte(gateSource), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// writeGateConfig writes the per-review-session gate config with the
// document path and allowed roots (primary root first).
func writeGateConfig(dataDir, reviewSessionID, documentPath string, allowedRoots []string) (string, error) {
	dir := filepath.Join(dataDir, "agents", "sessions", reviewSessionID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	cfg := gateConfig{DocumentPath: documentPath, AllowedRoots: allowedRoots}
	data, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "gate.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", err
	}
	return path, nil
}
