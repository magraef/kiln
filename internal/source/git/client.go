// Package git implements lightweight shallow/sparse Git package fetching with immediate worktree cleanup.
package git

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/magraef/kiln/internal/source/oci"
)

// FetchOptions configures shallow Git revision resolution and fetching.
type FetchOptions struct {
	URL        string
	Branch     string
	Tag        string
	Commit     string
	SparsePath string
	Username   string
	Password   string
	Token      string
	WorkDir    string
}

// FetchResult contains the resolved commit SHA and deterministic tar.gz snapshot of the repository subtree.
type FetchResult struct {
	Revision string
	Digest   string
	TarGz    []byte
	Size     int64
}

// Client executes shallow Git operations onto ephemeral scratch directories and cleans them up immediately.
type Client struct {
	gitBin string
}

// NewClient creates a Git Client using the system `git` binary.
func NewClient() *Client {
	return &Client{gitBin: "git"}
}

// ResolveCommit performs a cheap remote ref check (`git ls-remote`) without downloading repository blobs.
func (c *Client) ResolveCommit(ctx context.Context, opts FetchOptions) (string, error) {
	if strings.TrimSpace(opts.URL) == "" {
		return "", fmt.Errorf("git: repository url is required")
	}
	if opts.Commit != "" {
		return strings.TrimSpace(opts.Commit), nil
	}

	refArg := "HEAD"
	switch {
	case opts.Tag != "":
		refArg = "refs/tags/" + strings.TrimPrefix(opts.Tag, "refs/tags/")
	case opts.Branch != "":
		refArg = "refs/heads/" + strings.TrimPrefix(opts.Branch, "refs/heads/")
	}

	args := append(c.authArgs(opts), "ls-remote", "--exit-code", opts.URL, refArg)
	out, err := c.runGit(ctx, "", args...)
	if err != nil {
		return "", fmt.Errorf("git: ls-remote %q (%s): %w", opts.URL, refArg, err)
	}

	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 1 && fields[0] != "" {
			return fields[0], nil
		}
	}
	return "", fmt.Errorf("git: could not resolve ref %q in %q", refArg, opts.URL)
}

// Fetch performs a shallow (`--depth=1`), optionally sparse checkout into a temporary worktree,
// packs the checked-out files deterministically via oci.PackDir, and deletes the worktree immediately.
func (c *Client) Fetch(ctx context.Context, opts FetchOptions) (*FetchResult, error) {
	if strings.TrimSpace(opts.URL) == "" {
		return nil, fmt.Errorf("git: repository url is required")
	}

	baseDir := opts.WorkDir
	if baseDir == "" {
		baseDir = os.TempDir()
	}
	if err := os.MkdirAll(baseDir, 0o750); err != nil {
		return nil, fmt.Errorf("git: creating workdir %q: %w", baseDir, err)
	}
	tmpDir, err := os.MkdirTemp(baseDir, "kiln-git-*")
	if err != nil {
		return nil, fmt.Errorf("git: creating temporary checkout dir: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(tmpDir)
	}()

	if _, err := c.runGit(ctx, tmpDir, "init", "--quiet"); err != nil {
		return nil, fmt.Errorf("git: init: %w", err)
	}
	if _, err := c.runGit(ctx, tmpDir, "remote", "add", "origin", opts.URL); err != nil {
		return nil, fmt.Errorf("git: remote add: %w", err)
	}

	sparsePath := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(opts.SparsePath)), "./")
	sparsePath = strings.TrimPrefix(sparsePath, "/")
	if sparsePath != "" && sparsePath != "." {
		if _, err := c.runGit(ctx, tmpDir, "config", "core.sparseCheckout", "true"); err != nil {
			return nil, fmt.Errorf("git: enabling sparse checkout: %w", err)
		}
		sparseFile := filepath.Join(tmpDir, ".git", "info", "sparse-checkout")
		if err := os.MkdirAll(filepath.Dir(sparseFile), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(sparseFile, []byte(sparsePath+"\n"), 0o644); err != nil {
			return nil, fmt.Errorf("git: writing sparse-checkout patterns: %w", err)
		}
	}

	fetchRef := "HEAD"
	switch {
	case opts.Commit != "":
		fetchRef = strings.TrimSpace(opts.Commit)
	case opts.Tag != "":
		fetchRef = "refs/tags/" + strings.TrimPrefix(opts.Tag, "refs/tags/")
	case opts.Branch != "":
		fetchRef = "refs/heads/" + strings.TrimPrefix(opts.Branch, "refs/heads/")
	}

	fetchArgs := append(c.authArgs(opts), "fetch", "--depth=1", "--no-tags", "origin", fetchRef)
	if _, err := c.runGit(ctx, tmpDir, fetchArgs...); err != nil {
		return nil, fmt.Errorf("git: shallow fetch %q (%s): %w", opts.URL, fetchRef, err)
	}
	if _, err := c.runGit(ctx, tmpDir, "checkout", "--quiet", "--force", "FETCH_HEAD"); err != nil {
		return nil, fmt.Errorf("git: checkout FETCH_HEAD: %w", err)
	}

	revOut, err := c.runGit(ctx, tmpDir, "rev-parse", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("git: rev-parse HEAD: %w", err)
	}
	revision := strings.TrimSpace(revOut)

	tarGz, digest, err := oci.PackDir(tmpDir)
	if err != nil {
		return nil, fmt.Errorf("git: packing checkout: %w", err)
	}

	return &FetchResult{
		Revision: revision,
		Digest:   digest,
		TarGz:    tarGz,
		Size:     int64(len(tarGz)),
	}, nil
}

func (c *Client) authArgs(opts FetchOptions) []string {
	if opts.Token != "" && opts.Username == "" && opts.Password == "" {
		return []string{"-c", "http.extraHeader=Authorization: Bearer " + opts.Token}
	}
	if opts.Username != "" || opts.Password != "" {
		encoded := base64.StdEncoding.EncodeToString([]byte(opts.Username + ":" + opts.Password))
		return []string{"-c", "http.extraHeader=Authorization: Basic " + encoded}
	}
	return nil
}

func (c *Client) runGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, c.gitBin, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	// Never hang waiting for interactive credentials in headless controller execution.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg != "" {
			return "", fmt.Errorf("%w: %s", err, errMsg)
		}
		return "", err
	}
	return stdout.String(), nil
}
