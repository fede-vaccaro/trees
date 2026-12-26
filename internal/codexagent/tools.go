package codexagent

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

func tools() []any {
	tool := func(name, description string, required []string, properties map[string]any) any {
		return map[string]any{"type": "function", "name": name, "description": description,
			"inputSchema": map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}}
	}
	str := map[string]string{"type": "string"}
	return []any{
		tool("trees_read", "Read a text file or list a directory in a review repository. Paths are absolute or relative to the primary repository. For large files, offset is a zero-based byte offset.", []string{"path"}, map[string]any{"path": str, "offset": map[string]string{"type": "integer"}}),
		tool("trees_edit", "Replace one unique exact oldText with newText in the review document. Supply its path. For an empty file use empty oldText. Read it first.", []string{"path", "oldText", "newText"}, map[string]any{"path": str, "oldText": str, "newText": str}),
	}
}

// Workspace contains the canonical paths configured for one review.
type Workspace struct {
	Document string
	Roots    []string // primary, then references
}

func (w Workspace) Call(tool string, args json.RawMessage) (string, error) {
	var a struct {
		Path             string
		OldText, NewText *string
		Offset           int64
	}
	if len(w.Roots) == 0 || json.Unmarshal(args, &a) != nil || a.Path == "" || a.Offset < 0 {
		return "", errors.New("invalid trees tool arguments")
	}
	path := filepath.Clean(a.Path)
	if !filepath.IsAbs(path) {
		path = filepath.Join(w.Roots[0], path)
	}
	for i, dir := range w.Roots {
		rel, err := filepath.Rel(dir, path)
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			return "", err
		}
		defer root.Close()
		switch tool {
		case "trees_read":
			return read(root, rel, a.Offset)
		case "trees_edit":
			if i != 0 || path != w.Document {
				return "", errors.New("edits are limited to the review document")
			}
			if a.OldText == nil || a.NewText == nil {
				return "", errors.New("supply oldText and newText strings")
			}
			return edit(root, rel, *a.OldText, *a.NewText)
		default:
			return "", errors.New("unknown trees tool")
		}
	}
	return "", errors.New("outside allowed repositories")
}

func read(root *os.Root, rel string, offset int64) (string, error) {
	info, err := root.Stat(rel)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(rel))
		if err != nil {
			return "", err
		}
		var listing strings.Builder
		for _, e := range entries {
			listing.WriteString(e.Name())
			if e.IsDir() {
				listing.WriteString("/")
			}
			listing.WriteString("\n")
		}
		return listing.String(), nil
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("expected a regular file or directory")
	}
	f, err := root.Open(rel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	const size = 64 * 1024
	data, err := io.ReadAll(io.NewSectionReader(f, offset, size+1))
	if err != nil {
		return "", err
	}
	if len(data) > size {
		return string(data[:size]) + fmt.Sprintf("\n[Continue with offset %d]", offset+size), nil
	}
	return string(data), nil
}

func edit(root *os.Root, rel, oldText, newText string) (string, error) {
	info, err := root.Lstat(rel)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("review document must be a regular file")
	}
	data, err := root.ReadFile(rel)
	if err != nil {
		return "", err
	}
	// Count overlapping matches too, such as "aa" in "aaa".
	first := bytes.Index(data, []byte(oldText))
	if first < 0 || first != bytes.LastIndex(data, []byte(oldText)) {
		return "", errors.New("oldText must match exactly once. Read the current document and try again")
	}
	// Replace the directory entry atomically, without modifying hard links.
	tmp := filepath.Join(filepath.Dir(rel), ".trees-"+rand.Text())
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return "", err
	}
	defer root.Remove(tmp)
	_, err = f.Write(bytes.Replace(data, []byte(oldText), []byte(newText), 1))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	if err := root.Rename(tmp, rel); err != nil {
		return "", err
	}
	return "Edited the document.", nil
}
