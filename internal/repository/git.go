package repository

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxPatchBytes  = 16 << 20
	maxSourceBytes = 1 << 20
)

type Snapshot struct {
	root      string
	Base      string
	Head      string
	MergeBase string
	gitSlots  chan struct{}
}

type Side string

const (
	Old Side = "old"
	New Side = "new"
)

func Open(ctx context.Context, root, base, head string) (*Snapshot, error) {
	return open(ctx, root, base, head, 0)
}

// OpenLimited applies a per-snapshot ceiling to concurrent Git commands,
// including repository-wide searches and direct reads.
func OpenLimited(ctx context.Context, root, base, head string, gitConcurrency int) (*Snapshot, error) {
	return open(ctx, root, base, head, gitConcurrency)
}

func open(ctx context.Context, root, base, head string, gitConcurrency int) (*Snapshot, error) {
	absolute, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	repo := &Snapshot{root: absolute}
	if gitConcurrency > 0 {
		repo.gitSlots = make(chan struct{}, gitConcurrency)
	}
	if repo.Base, err = repo.commit(ctx, base); err != nil {
		return nil, fmt.Errorf("resolve base %q: %w", base, err)
	}
	if repo.Head, err = repo.commit(ctx, head); err != nil {
		return nil, fmt.Errorf("resolve head %q: %w", head, err)
	}
	data, err := repo.git(ctx, 256, "merge-base", repo.Base, repo.Head)
	if err != nil {
		return nil, fmt.Errorf("find merge base: %w", err)
	}
	repo.MergeBase = strings.TrimSpace(string(data))
	return repo, nil
}

func (s *Snapshot) commit(ctx context.Context, ref string) (string, error) {
	if ref == "" {
		return "", errors.New("empty revision")
	}
	data, err := s.git(ctx, 256, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	return strings.TrimSpace(string(data)), err
}

func (s *Snapshot) revision(side Side) (string, bool) {
	switch side {
	case Old:
		return s.MergeBase, true
	case New:
		return s.Head, true
	default:
		return "", false
	}
}

func ValidPath(path string) bool {
	return path != "." && fs.ValidPath(path) && !strings.ContainsRune(path, 0) && len(path) <= 1024
}

func sensitivePath(name string) bool {
	base := strings.ToLower(path.Base(name))
	switch base {
	case "id_rsa", "id_ed25519", "id_ecdsa", "credentials.json", ".netrc", ".npmrc", ".pypirc":
		return true
	}
	if base == ".env" || strings.HasPrefix(base, ".env.") {
		return !(strings.HasSuffix(base, ".example") || strings.HasSuffix(base, ".sample") || strings.HasSuffix(base, ".template"))
	}
	switch path.Ext(base) {
	case ".pem", ".key", ".p12", ".pfx", ".jks", ".keystore":
		return true
	}
	return false
}

// Source reads one validated text blob, preserving its line endings.
func (s *Snapshot) Source(ctx context.Context, side Side, path string) (string, error) {
	spec, err := s.sourceObject(side, path)
	if err != nil {
		return "", err
	}
	data, err := s.git(ctx, maxSourceBytes, "cat-file", "blob", spec)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return "", errors.New("source is binary or non-UTF-8")
	}
	return string(data), nil
}

func (s *Snapshot) sourceObject(side Side, path string) (string, error) {
	ref, ok := s.revision(side)
	if !ok || !ValidPath(path) || sensitivePath(path) {
		return "", errors.New("invalid source location")
	}
	return ref + ":" + path, nil
}

func (s *Snapshot) Lines(ctx context.Context, side Side, path string) ([]string, error) {
	text, err := s.Source(ctx, side, path)
	if err != nil {
		return nil, err
	}
	if text == "" {
		return nil, nil
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i := range lines {
		lines[i] = strings.TrimSuffix(lines[i], "\r")
	}
	return lines, nil
}

type boundedBuffer struct {
	bytes.Buffer
	limit    int
	exceeded bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.limit {
		b.exceeded = true
		return 0, errors.New("output limit exceeded")
	}
	return b.Buffer.Write(p)
}

func (s *Snapshot) acquireGit(ctx context.Context) (func(), error) {
	if s.gitSlots == nil {
		return func() {}, ctx.Err()
	}
	select {
	case s.gitSlots <- struct{}{}:
		return func() { <-s.gitSlots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Snapshot) gitCommand(ctx context.Context, args ...string) *exec.Cmd {
	options := []string{"--no-pager", "-C", s.root, "-c", "color.ui=false", "-c", "core.quotePath=false"}
	cmd := exec.CommandContext(ctx, "git", append(options, args...)...)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1")
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

func (s *Snapshot) git(ctx context.Context, limit int, args ...string) ([]byte, error) {
	release, err := s.acquireGit(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	cmd := s.gitCommand(ctx, args...)
	out := &boundedBuffer{limit: limit}
	stderr := &boundedBuffer{limit: 4096}
	cmd.Stdout, cmd.Stderr = out, stderr
	err = cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if out.exceeded {
		return nil, fmt.Errorf("git %s exceeded the %d-byte output limit", args[0], limit)
	}
	if err := checkGitExit(args[0], err, stderr.String()); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func checkGitExit(command string, err error, diagnostic string) error {
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	if command == "grep" && errors.As(err, &exit) && exit.ExitCode() == 1 && diagnostic == "" {
		return nil // grep found no matches
	}
	return fmt.Errorf("git %s: %w: %s", command, err, strings.TrimSpace(diagnostic))
}
