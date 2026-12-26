// Command trees serves a local Markdown review UI with comments, anchors,
// revisions and an OpenCode-backed review agent.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"trees/internal/server"
	"trees/internal/session"
	"trees/internal/store"
)

type refFlags []store.Repo

func (r *refFlags) String() string { return "" }
func (r *refFlags) Set(v string) error {
	alias, path, ok := strings.Cut(v, "=")
	if !ok {
		path = alias
		alias = ""
	}
	if strings.TrimSpace(path) == "" {
		return errors.New("empty reference path")
	}
	*r = append(*r, store.Repo{Alias: strings.TrimSpace(alias), Path: strings.TrimSpace(path)})
	return nil
}

func defaultDataDir() string {
	if runtime.GOOS == "windows" {
		if appData := os.Getenv("AppData"); appData != "" {
			return filepath.Join(appData, "trees")
		}
		if d, err := os.UserConfigDir(); err == nil {
			return filepath.Join(d, "trees")
		}
	}
	if runtime.GOOS == "darwin" {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, "Library", "Application Support", "trees")
		}
	}
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, "trees")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".", ".trees")
	}
	return filepath.Join(home, ".local", "share", "trees")
}

func randomToken() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

func findRepoRoot(dir string) string {
	cur, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	for {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return dir
		}
		cur = parent
	}
}

func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	return cmd.Start()
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "trees:", err)
		os.Exit(1)
	}
}

func run() error {
	var refs refFlags
	dataDir := flag.String("data-dir", "", "application data directory (default platform data dir)")
	repoRoot := flag.String("repo", "", "primary repository root (default: enclosing git root or the document's directory)")
	flag.Var(&refs, "ref", "read-only reference repository as alias=path (repeatable)")
	agentName := flag.String("agent", "opencode", "agent backend: opencode, pi, omp, claude, or codex")
	noBrowser := flag.Bool("no-browser", false, "do not open the browser automatically")
	noAgent := flag.Bool("no-agent", false, "run without an agent backend")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "Usage: trees [flags] <document.md>\n\nFlags:\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 1 {
		flag.Usage()
		return errors.New("exactly one Markdown document path is required")
	}
	switch *agentName {
	case "codex-cli":
		*agentName = "codex"
	case "opencode", "pi", "omp", "claude", "codex":
	default:
		return fmt.Errorf("invalid --agent %q: expected opencode, pi, omp, claude, or codex", *agentName)
	}
	docPath := flag.Arg(0)
	dir := *dataDir
	if dir == "" {
		dir = defaultDataDir()
	}
	st, err := store.Open(dir)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	hub := server.NewEventHub()
	var backend session.AgentBackend
	if !*noAgent {
		switch *agentName {
		case "opencode":
			backend = session.NewManagedBackend(st, "")
		case "pi", "omp":
			backend = session.NewPIBackend(st, *agentName, dir)
		case "codex":
			backend = session.NewCodexBackend(st, dir)
		case "claude":
			backend = session.NewClaudeBackend(st, dir)
		}
	}
	mgr := session.NewManager(session.Options{
		Store:   st,
		Backend: backend,
		Agent:   *agentName,
		OnEvent: hub.Publish,
	})
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := mgr.Start(ctx); err != nil {
		return fmt.Errorf("start sessions: %w", err)
	}

	root := *repoRoot
	if root == "" {
		if abs, err := filepath.Abs(docPath); err == nil {
			root = findRepoRoot(filepath.Dir(abs))
		} else {
			root = filepath.Dir(docPath)
		}
	}
	sess, err := mgr.OpenSession(ctx, docPath, root, refs)
	if err != nil {
		_ = mgr.Close(context.Background())
		return err
	}
	srv, err := server.New(server.Options{
		Manager:        mgr,
		Store:          st,
		Hub:            hub,
		Token:          randomToken(),
		CurrentSession: sess.ID,
	})
	if err != nil {
		_ = mgr.Close(context.Background())
		return err
	}
	url, err := srv.Listen()
	if err != nil {
		_ = mgr.Close(context.Background())
		return err
	}
	fmt.Fprintf(os.Stderr, "trees: %s (%s)\n", url, sess.DocumentPath)
	if !*noBrowser {
		if err := openBrowser(url); err != nil {
			fmt.Fprintf(os.Stderr, "trees: could not open browser: %v\n", err)
		}
	}
	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Close(shutdownCtx)
	return mgr.Close(shutdownCtx)
}
