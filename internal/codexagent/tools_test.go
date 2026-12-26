package codexagent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestWorkspace(t *testing.T) {
	root, ref := t.TempDir(), t.TempDir()
	doc := filepath.Join(root, "review.md")
	reference := filepath.Join(ref, "ref.txt")
	for _, path := range []string{doc, reference, filepath.Join(root, "other")} {
		if err := os.WriteFile(path, []byte("this target"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	w := Workspace{Document: doc, Roots: []string{root, ref}}
	call := func(tool, path, old string, allowed bool) string {
		t.Helper()
		args, _ := json.Marshal(map[string]string{"path": path, "oldText": old, "newText": "change"})
		result, err := w.Call(tool, args)
		if (err == nil) != allowed {
			t.Fatalf("%s %q: %q, %v", tool, path, result, err)
		}
		return result
	}
	call("trees_read", ".", "", true)
	if call("trees_read", reference, "", true) != "this target" {
		t.Fatal("incorrect reference read")
	}
	call("trees_read", "../outside", "", false)
	call("trees_edit", reference, "target", false)
	call("trees_edit", "other", "target", false)
	call("trees_edit", doc, "missing", false)
	call("trees_edit", doc, "t", false)
	call("trees_edit", "review.md", "target", true)
	if call("trees_read", doc, "", true) != "this change" {
		t.Fatal("incorrect edit")
	}
	if err := os.Symlink(reference, filepath.Join(root, "link")); err == nil {
		call("trees_read", "link", "", false)
		call("trees_edit", "link", "target", false)
	}
}
