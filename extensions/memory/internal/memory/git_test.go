package memory

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init")
	runGit(t, dir, "config", "user.name", "Test User")
	runGit(t, dir, "config", "user.email", "test@example.com")
	return dir
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestGitHeadCommit(t *testing.T) {
	ctx := context.Background()

	// Empty or missing repo root returns "".
	if got := GitHeadCommit(ctx, ""); got != "" {
		t.Fatalf("empty repoRoot: got %q, want empty", got)
	}
	if got := GitHeadCommit(ctx, filepath.Join(t.TempDir(), "missing")); got != "" {
		t.Fatalf("missing repoRoot: got %q, want empty", got)
	}

	// Non-git directory returns "".
	nonRepo := t.TempDir()
	if got := GitHeadCommit(ctx, nonRepo); got != "" {
		t.Fatalf("non-git dir: got %q, want empty", got)
	}

	// Fresh git repo with no commits returns "".
	repo := initTestGitRepo(t)
	if got := GitHeadCommit(ctx, repo); got != "" {
		t.Fatalf("empty git repo: got %q, want empty", got)
	}

	// Repo with a commit returns valid 40-char lowercase hex SHA.
	writeTestFile(t, filepath.Join(repo, "sub", "hello.txt"), "v1\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "initial")

	sha := GitHeadCommit(ctx, repo)
	if len(sha) != 40 {
		t.Fatalf("HEAD SHA length = %d (%q), want 40", len(sha), sha)
	}
	if !gitHeadCommitRe.MatchString(sha) || sha != strings.ToLower(sha) {
		t.Fatalf("HEAD SHA %q is not lowercase hex", sha)
	}

	// Subdirectory resolves the same HEAD SHA.
	if got := GitHeadCommit(ctx, filepath.Join(repo, "sub")); got != sha {
		t.Fatalf("subdir HEAD SHA = %q, want %q", got, sha)
	}

	// Pre-cancelled context returns "".
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if got := GitHeadCommit(cancelled, repo); got != "" {
		t.Fatalf("cancelled ctx: got %q, want empty", got)
	}
}

func TestGitDiffWorkingTree(t *testing.T) {
	ctx := context.Background()
	repo := initTestGitRepo(t)
	outside := t.TempDir()
	writeTestFile(t, filepath.Join(outside, "secret.txt"), "top-secret\n")

	fileA := filepath.Join(repo, "a.txt")
	fileB := filepath.Join(repo, "b.txt")
	fileDel := filepath.Join(repo, "deleted.txt")
	writeTestFile(t, fileA, "a-v1\n")
	writeTestFile(t, fileB, "b-v1\n")
	writeTestFile(t, fileDel, "gone-soon\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "v1")

	baseCommit := GitHeadCommit(ctx, repo)
	if baseCommit == "" {
		t.Fatal("expected non-empty baseCommit")
	}

	// No changes against baseCommit produces empty diff and no error.
	diff, err := GitDiffWorkingTree(ctx, repo, baseCommit, []string{"a.txt", "b.txt"})
	if err != nil {
		t.Fatalf("clean diff failed: %v", err)
	}
	if diff != "" {
		t.Fatalf("expected empty diff, got:\n%s", diff)
	}

	// Commit a change to a.txt and leave b.txt modified in the working tree.
	writeTestFile(t, fileA, "a-v2-committed\n")
	runGit(t, repo, "add", "a.txt")
	runGit(t, repo, "commit", "-m", "v2")
	writeTestFile(t, fileB, "b-v2-uncommitted\n")
	if err := os.Remove(fileDel); err != nil {
		t.Fatalf("remove deleted.txt: %v", err)
	}

	diff, err = GitDiffWorkingTree(ctx, repo, baseCommit, []string{"a.txt", "b.txt", "deleted.txt"})
	if err != nil {
		t.Fatalf("working-tree diff failed: %v", err)
	}
	for _, want := range []string{"-a-v1", "+a-v2-committed", "-b-v1", "+b-v2-uncommitted", "-gone-soon"} {
		if !strings.Contains(diff, want) {
			t.Errorf("diff missing %q:\n%s", want, diff)
		}
	}

	// Reject flag-like and invalid baseCommit values.
	for _, badCommit := range []string{"", "abc", "HEAD", "--exec=id", "--output=/tmp/x", "-p", baseCommit + "\n"} {
		if _, err := GitDiffWorkingTree(ctx, repo, badCommit, []string{"a.txt"}); err == nil {
			t.Errorf("expected error for invalid baseCommit %q", badCommit)
		}
	}

	// Unknown valid-hex commit surfaces git stderr cleanly.
	if _, err := GitDiffWorkingTree(ctx, repo, strings.Repeat("0", 40), []string{"a.txt"}); err == nil {
		t.Error("expected error for nonexistent commit hash")
	}

	// Create symlink escaping outside repo.
	escapeLink := filepath.Join(repo, "escape_secret.txt")
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), escapeLink); err != nil {
		t.Fatalf("symlink escape: %v", err)
	}
	escapeDir := filepath.Join(repo, "escape_dir")
	if err := os.Symlink(outside, escapeDir); err != nil {
		t.Fatalf("symlink escape dir: %v", err)
	}

	// Reject traversal, absolute paths, leading dashes, empty paths, and symlink escapes.
	badPaths := [][]string{
		{},
		{""},
		{"   "},
		{"../etc/passwd"},
		{"sub/../../etc/passwd"},
		{"/etc/passwd"},
		{filepath.Join(repo, "a.txt")},
		{"-a.txt"},
		{"--stat"},
		{"escape_secret.txt"},
		{"escape_dir/secret.txt"},
		{"escape_dir/missing.txt"},
	}
	for _, paths := range badPaths {
		if _, err := GitDiffWorkingTree(ctx, repo, baseCommit, paths); err == nil {
			t.Errorf("expected error for rejected paths %v", paths)
		}
	}

	// Mixed valid and invalid paths diff only the valid path.
	mixed, err := GitDiffWorkingTree(ctx, repo, baseCommit, []string{"../etc/passwd", "-bad", "escape_dir/secret.txt", "a.txt", "a.txt"})
	if err != nil {
		t.Fatalf("mixed diff failed: %v", err)
	}
	if !strings.Contains(mixed, "+a-v2-committed") || strings.Contains(mixed, "top-secret") {
		t.Fatalf("unexpected mixed diff:\n%s", mixed)
	}

	// Truncate oversized diff output above 64 KiB.
	big := strings.Repeat("line-of-text-for-truncation-test\n", 3000)
	bigFile := filepath.Join(repo, "big.txt")
	writeTestFile(t, bigFile, "small\n")
	runGit(t, repo, "add", "big.txt")
	runGit(t, repo, "commit", "-m", "add big")
	bigBase := GitHeadCommit(ctx, repo)
	writeTestFile(t, bigFile, big)

	truncated, err := GitDiffWorkingTree(ctx, repo, bigBase, []string{"big.txt"})
	if err != nil {
		t.Fatalf("large diff failed: %v", err)
	}
	if !strings.Contains(truncated, "truncated at 65536 bytes") {
		t.Fatalf("expected truncation notice, got len=%d", len(truncated))
	}
	if len(truncated) > maxGitDiffBytes+128 {
		t.Fatalf("truncated diff exceeded bound: len=%d", len(truncated))
	}
}

func TestContainPathInRoot(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	sibling := filepath.Join(base, "repo2")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{repo, sibling, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	realRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatalf("eval symlinks repo: %v", err)
	}
	realRepo = filepath.Clean(realRepo)

	writeTestFile(t, filepath.Join(repo, "dir", "file.txt"), "ok")
	writeTestFile(t, filepath.Join(sibling, "sib.txt"), "sibling")
	writeTestFile(t, filepath.Join(outside, "secret.txt"), "secret")

	// Symlink staying inside repo (file and dir).
	if err := os.Symlink(filepath.Join(repo, "dir", "file.txt"), filepath.Join(repo, "in_link.txt")); err != nil {
		t.Fatalf("symlink in_link: %v", err)
	}
	if err := os.Symlink(filepath.Join(repo, "dir"), filepath.Join(repo, "in_dir")); err != nil {
		t.Fatalf("symlink in_dir: %v", err)
	}

	// Symlinks escaping outside repo (existing, missing under escaping dir, sibling prefix, dangling).
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(repo, "out_file")); err != nil {
		t.Fatalf("symlink out_file: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "out_dir")); err != nil {
		t.Fatalf("symlink out_dir: %v", err)
	}
	if err := os.Symlink(sibling, filepath.Join(repo, "sib_dir")); err != nil {
		t.Fatalf("symlink sib_dir: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "nonexistent.txt"), filepath.Join(repo, "dangling_out")); err != nil {
		t.Fatalf("symlink dangling_out: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "nonexistent_dir"), filepath.Join(repo, "dangling_out_dir")); err != nil {
		t.Fatalf("symlink dangling_out_dir: %v", err)
	}
	if err := os.Symlink(filepath.Join("..", "outside", "missing.txt"), filepath.Join(repo, "dangling_rel_out")); err != nil {
		t.Fatalf("symlink dangling_rel_out: %v", err)
	}
	if err := os.Symlink(filepath.Join(repo, "loop_b"), filepath.Join(repo, "loop_a")); err != nil {
		t.Fatalf("symlink loop_a: %v", err)
	}
	if err := os.Symlink(filepath.Join(repo, "loop_a"), filepath.Join(repo, "loop_b")); err != nil {
		t.Fatalf("symlink loop_b: %v", err)
	}

	cases := []struct {
		name    string
		root    string
		rel     string
		wantOK  bool
		wantAbs string
	}{
		{"normal file", repo, "dir/file.txt", true, filepath.Join(realRepo, "dir", "file.txt")},
		{"missing file direct", repo, "deleted.txt", true, filepath.Join(realRepo, "deleted.txt")},
		{"missing file nested", repo, "deleted_dir/sub/file.txt", true, filepath.Join(realRepo, "deleted_dir", "sub", "file.txt")},
		{"symlink inside file", repo, "in_link.txt", true, filepath.Join(realRepo, "dir", "file.txt")},
		{"missing under symlink inside dir", repo, "in_dir/missing.txt", true, filepath.Join(realRepo, "dir", "missing.txt")},
		{"empty path", repo, "", false, ""},
		{"whitespace path", repo, "   ", false, ""},
		{"dot path", repo, ".", false, ""},
		{"dot dot path", repo, "..", false, ""},
		{"nul byte", repo, "dir/fi\x00le.txt", false, ""},
		{"parent traversal", repo, "../outside/secret.txt", false, ""},
		{"nested traversal", repo, "dir/../../outside/secret.txt", false, ""},
		{"sibling prefix traversal", repo, "../repo2/sib.txt", false, ""},
		{"absolute outside", repo, filepath.Join(outside, "secret.txt"), false, ""},
		{"absolute inside", repo, filepath.Join(repo, "dir", "file.txt"), false, ""},
		{"symlink escape file", repo, "out_file", false, ""},
		{"symlink escape dir existing", repo, "out_dir/secret.txt", false, ""},
		{"symlink escape dir missing", repo, "out_dir/missing.txt", false, ""},
		{"symlink sibling prefix", repo, "sib_dir/sib.txt", false, ""},
		{"dangling symlink outside", repo, "dangling_out", false, ""},
		{"dangling symlink dir outside", repo, "dangling_out_dir/sub/file.txt", false, ""},
		{"dangling relative symlink outside", repo, "dangling_rel_out", false, ""},
		{"symlink loop", repo, "loop_a", false, ""},
		{"empty root", "", "dir/file.txt", false, ""},
		{"missing root", filepath.Join(base, "does-not-exist"), "file.txt", false, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ContainPathInRoot(tc.root, tc.rel)
			if ok != tc.wantOK {
				t.Fatalf("ContainPathInRoot(%q, %q) ok=%v (got %q), want ok=%v", tc.root, tc.rel, ok, got, tc.wantOK)
			}
			if tc.wantOK && got != tc.wantAbs {
				t.Fatalf("ContainPathInRoot(%q, %q) = %q, want %q", tc.root, tc.rel, got, tc.wantAbs)
			}
		})
	}
}
