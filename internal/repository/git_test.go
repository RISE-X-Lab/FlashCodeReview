package repository

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSnapshotPathsAndBoundaries(t *testing.T) {
	root := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		data, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, data)
		}
		return strings.TrimSpace(string(data))
	}
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, path), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "-q")
	run("config", "user.name", "FlashCodeReview Test")
	run("config", "user.email", "test@example.invalid")
	write("old[2].go", []byte("package demo\nfunc targetName() {}\n"))
	write("image.bin", []byte{0, 3, 2})
	write(".env", []byte("targetName = fixture-old"))
	run("add", ".")
	run("commit", "-qm", "initial")
	base := run("rev-parse", "HEAD")
	run("mv", "old[2].go", "new[2].go")
	write("image.bin", []byte{0, 5, 2})
	write(".env", []byte("targetName = fixture-new"))
	run("commit", "-qam", "rename")
	ctx := context.Background()
	repo, err := Open(ctx, root, base, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	files, err := repo.Files(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 3 || files[0].Path != ".env" || files[0].Unreviewable != "credential-bearing path" ||
		files[1].Path != "image.bin" || files[1].Unreviewable == "" ||
		files[2].PreviousPath != "old[2].go" || files[2].Path != "new[2].go" || files[2].Status != 'R' {
		t.Fatalf("unexpected changes: %+v", files)
	}
	hits, err := repo.Search(ctx, New, "targetName", "new[2].go")
	if err != nil || len(hits) != 1 || hits[0].Path != "new[2].go" || hits[0].Line != 2 {
		t.Fatalf("literal search failed: %v, %v", hits, err)
	}
	hits, err = repo.Search(ctx, New, "targetName", "")
	if err != nil || len(hits) != 1 || hits[0].Path != "new[2].go" {
		t.Fatalf("search returned a credential path: %v, %v", hits, err)
	}
	if _, err := repo.Lines(ctx, Old, ".env"); err == nil {
		t.Fatal("read accepted a credential path")
	}
}
