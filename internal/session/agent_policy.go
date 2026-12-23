package session

import "path/filepath"

// toolCallAllowed is the pure-Go mirror of the gate rules used by the claude
// policy handler and tests. pathKnown is false when the tool's expected path
// field is missing or not a string, so the caller can park instead of
// auto-denying.
func toolCallAllowed(documentPath string, allowedRoots []string, tool string, input map[string]any) (allowed bool, pathKnown bool) {
	doc := realishPath(documentPath)
	roots := make([]string, 0, len(allowedRoots))
	for _, r := range allowedRoots {
		roots = append(roots, realishPath(r))
	}
	inside := func(p string) bool {
		p = realishPath(p)
		for _, r := range roots {
			if r != "" && (p == r || len(p) > len(r) && p[:len(r)+1] == r+string(filepath.Separator)) {
				return true
			}
		}
		return false
	}
	strField := func(key string) (string, bool) {
		v, ok := input[key]
		if !ok || v == nil {
			return "", false
		}
		s, ok := v.(string)
		if !ok || s == "" {
			return "", false
		}
		return s, true
	}
	switch tool {
	case "Read":
		p, ok := strField("file_path")
		if !ok {
			return false, false
		}
		return inside(p), true
	case "Glob", "Grep":
		p, ok := strField("path")
		if !ok {
			if _, exists := input["path"]; exists {
				return false, false
			}
			// Optional: defaults to the primary root.
			if len(roots) > 0 {
				return true, true
			}
			return false, true
		}
		return inside(p), true
	case "Edit", "Write":
		p, ok := strField("file_path")
		if !ok {
			return false, false
		}
		return realishPath(p) == doc && doc != "", true
	}
	return false, true
}

// realishPath resolves symlinks when the target exists, mirroring
// fs.realpathSync, and otherwise cleans the path.
func realishPath(p string) string {
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = filepath.Clean(p)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	return abs
}
