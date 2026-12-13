package gitsync

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIRunnerRealGit(t *testing.T) {
	repo := newTestRepo(t)
	repo.write("README.md", "hello\n")
	sha := repo.commitAll("initial")

	var runner CLIRunner
	out, err := runner.Run(context.Background(), repo.work, "rev-parse", "HEAD")
	if err != nil {
		t.Fatalf("rev-parse: %v", err)
	}
	if strings.TrimSpace(out) != sha {
		t.Errorf("rev-parse = %q, want %q", strings.TrimSpace(out), sha)
	}

	// Failure paths surface git's stderr in the error.
	if _, err := runner.Run(context.Background(), repo.work, "rev-parse", "--verify", "nosuchref"); err == nil {
		t.Fatal("expected error for invalid ref")
	} else if !strings.Contains(err.Error(), "git rev-parse") {
		t.Errorf("error %q should name the git command", err.Error())
	}

	// A missing binary fails cleanly.
	missing := CLIRunner{Bin: filepath.Join(t.TempDir(), "no-such-git")}
	if _, err := missing.Run(context.Background(), repo.work, "status"); err == nil {
		t.Fatal("expected error for missing git binary")
	}
}

func TestGitClientCloneAndFetchReset(t *testing.T) {
	ctx := context.Background()
	remote := newTestRepo(t)
	remote.write("gpu/image.yaml", "name: gpu\narch: x86_64\nsource:\n  oci_ref: x:1\n")
	remote.write("gpu/Containerfile", "FROM scratch\n")
	sha1 := remote.commitAll("first")

	client := &gitClient{runner: CLIRunner{}}
	dest := filepath.Join(t.TempDir(), "clone")

	// file:// forces the network transport so --depth is honored (git
	// silently ignores shallow flags for plain local-path clones).
	if err := client.CloneShallow(ctx, "file://"+remote.bare, "main", dest); err != nil {
		t.Fatalf("CloneShallow: %v", err)
	}
	if !IsGitClone(dest) {
		t.Fatal("clone is not detected as a git work tree")
	}
	// --depth 1 must produce a shallow clone.
	if _, err := os.Stat(filepath.Join(dest, ".git", "shallow")); err != nil {
		t.Errorf("expected shallow marker in clone: %v", err)
	}
	head, err := client.Head(ctx, dest)
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	if head != sha1 {
		t.Errorf("Head = %q, want %q", head, sha1)
	}

	// New remote commit → FetchReset advances the clone.
	remote.write("gpu/image.yaml", "name: gpu\narch: arm64\nsource:\n  oci_ref: x:2\n")
	sha2 := remote.commitAll("second")
	if err := client.FetchReset(ctx, dest, "main"); err != nil {
		t.Fatalf("FetchReset: %v", err)
	}
	head, err = client.Head(ctx, dest)
	if err != nil {
		t.Fatalf("Head after fetch: %v", err)
	}
	if head != sha2 {
		t.Errorf("Head = %q, want %q after fetch", head, sha2)
	}
	data, err := os.ReadFile(filepath.Join(dest, "gpu", "image.yaml"))
	if err != nil {
		t.Fatalf("read synced file: %v", err)
	}
	if !strings.Contains(string(data), "arm64") {
		t.Errorf("work tree not updated:\n%s", data)
	}

	// FetchReset against a non-clone fails.
	if err := client.FetchReset(ctx, t.TempDir(), "main"); err == nil {
		t.Fatal("expected FetchReset error on non-clone dir")
	}
}

func TestGitClientFakeRunnerErrors(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("boom")

	failing := &fakeRunner{runFn: func(ctx context.Context, dir string, args []string) (string, error) {
		return "", boom
	}}
	client := &gitClient{runner: failing}
	if err := client.CloneShallow(ctx, "file:///x", "main", filepath.Join(t.TempDir(), "c")); !errors.Is(err, boom) {
		t.Errorf("CloneShallow err = %v, want %v", err, boom)
	}
	if err := client.FetchReset(ctx, "/tmp", "main"); !errors.Is(err, boom) {
		t.Errorf("FetchReset err = %v, want %v", err, boom)
	}
	if _, err := client.Head(ctx, "/tmp"); !errors.Is(err, boom) {
		t.Errorf("Head err = %v, want %v", err, boom)
	}

	// Head trims whitespace from runner output.
	padded := &fakeRunner{runFn: func(ctx context.Context, dir string, args []string) (string, error) {
		return "  abc123\n", nil
	}}
	head, err := (&gitClient{runner: padded}).Head(ctx, "/tmp")
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	if head != "abc123" {
		t.Errorf("Head = %q, want %q", head, "abc123")
	}

	if failing.count() != 3 {
		t.Errorf("fake runner recorded %d calls, want 3", failing.count())
	}
}
