package verifystatic

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTreeInventoryReadsIndexedPathsOnly(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, ".githooks"), 0o700)
	os.WriteFile(filepath.Join(root, ".githooks", "dir_entries_allowlist.txt"), nil, 0o600)
	os.WriteFile(filepath.Join(root, ".githooks", "dir_files_allowlist.txt"), nil, 0o600)
	os.MkdirAll(filepath.Join(root, "target", "child"), 0o700)
	os.WriteFile(filepath.Join(root, "target", "child", "test_test.go"), []byte("package p\n"), 0o600)
	os.WriteFile(filepath.Join(root, "target", "a.go"), []byte("package p\nlast"), 0o600)
	os.WriteFile(filepath.Join(root, "target", "a_test.go"), []byte("package p\n"), 0o600)
	os.WriteFile(filepath.Join(root, "target", "generated.ts"), []byte("// Code generated\n"), 0o600)
	tree, err := InspectTree(root, "target", []string{"target/a.go", "target/a_test.go", "target/generated.ts", "target/child/test_test.go"})
	if err != nil {
		t.Fatal(err)
	}
	if tree.Sources.Current != 1 || tree.Files.Current != 2 || tree.ChildCodeDirectories.Current != 1 {
		t.Fatalf("inventory mismatch: %+v", tree)
	}
	if tree.FilesByLineCount[0].Lines != 2 {
		t.Fatalf("unterminated final line: %+v", tree.FilesByLineCount)
	}
}
