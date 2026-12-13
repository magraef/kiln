// Package git implements pure-Go lightweight shallow Git package fetching with bounded on-disk storage
// and immediate temporary storage cleanup so kilnd can run on distroless images without a git binary.
package git

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/go-git/go-billy/v5/osfs"
	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"github.com/go-git/go-git/v5/storage/filesystem"
	"github.com/go-git/go-git/v5/storage/memory"
	"github.com/magraef/kiln/internal/source/oci"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

const (
	// defaultObjectCacheBytes bounds go-git's in-memory object LRU cache to keep kilnd RSS low.
	defaultObjectCacheBytes cache.FileSize = 2 * cache.MiByte
)

// FetchOptions configures pure-Go shallow Git revision resolution and fetching.
type FetchOptions struct {
	URL        string
	Branch     string
	Tag        string
	Commit     string
	SparsePath string

	// HTTPS authentication credentials.
	Username string
	Password string
	Token    string

	// SSH authentication credentials.
	SSHPrivateKey         []byte
	SSHKeyPassword        string
	SSHUser               string
	KnownHosts            []byte
	InsecureIgnoreHostKey bool

	// Local CLI ambient credentials (opt-in; never enabled by kilnd).
	// When UseLocalAuth is true and no explicit credentials are set, Client falls back
	// to SSHKeyFile / ssh-agent / ~/.ssh keys for SSH URLs and KILN_GIT_TOKEN /
	// `git credential fill` for HTTP(S) URLs.
	UseLocalAuth   bool
	SSHKeyFile     string
	KnownHostsFile string

	// WorkDir is the base directory for ephemeral on-disk Git object storage (e.g. bounded emptyDir).
	WorkDir string
	// MaxArchiveBytes caps total uncompressed file bytes extracted from the Git tree.
	MaxArchiveBytes int64
}

// FetchResult contains the resolved commit SHA, metadata, and deterministic tar.gz snapshot of the repository subtree.
type FetchResult struct {
	Revision string
	Digest   string
	Message  string
	Author   string
	TarGz    []byte
	Size     int64
}

// Client executes pure-Go shallow Git operations onto ephemeral on-disk storage and cleans it up immediately.
type Client struct{}

// NewClient creates a pure-Go Git Client with zero external binary dependencies.
func NewClient() *Client {
	return &Client{}
}

// ResolveCommit performs a cheap remote reference listing without downloading repository blobs.
func (c *Client) ResolveCommit(ctx context.Context, opts FetchOptions) (string, error) {
	if strings.TrimSpace(opts.URL) == "" {
		return "", fmt.Errorf("git: repository url is required")
	}
	if commit := strings.TrimSpace(opts.Commit); commit != "" {
		return commit, nil
	}

	authMethod, err := buildAuth(ctx, opts)
	if err != nil {
		return "", err
	}

	remote := gogit.NewRemote(memory.NewStorage(), &config.RemoteConfig{
		Name: "origin",
		URLs: []string{opts.URL},
	})
	refs, err := remote.ListContext(ctx, &gogit.ListOptions{
		Auth:          authMethod,
		PeelingOption: gogit.AppendPeeled,
	})
	if err != nil {
		return "", fmt.Errorf("git: listing remote refs for %q: %w", redactGitURL(opts.URL), err)
	}

	var targetRef plumbing.ReferenceName
	switch {
	case strings.TrimSpace(opts.Tag) != "":
		tag := strings.TrimPrefix(strings.TrimSpace(opts.Tag), "refs/tags/")
		targetRef = plumbing.NewTagReferenceName(tag)
	case strings.TrimSpace(opts.Branch) != "":
		branch := strings.TrimPrefix(strings.TrimSpace(opts.Branch), "refs/heads/")
		targetRef = plumbing.NewBranchReferenceName(branch)
	default:
		targetRef = plumbing.HEAD
	}

	return resolveRefHash(refs, targetRef)
}

// Fetch performs a pure-Go shallow bare fetch into a bounded ephemeral on-disk store,
// packs the requested subtree (or full repo) deterministically via oci.PackFiles,
// and deletes the temporary Git storage immediately before returning.
func (c *Client) Fetch(ctx context.Context, opts FetchOptions) (*FetchResult, error) {
	if strings.TrimSpace(opts.URL) == "" {
		return nil, fmt.Errorf("git: repository url is required")
	}

	authMethod, err := buildAuth(ctx, opts)
	if err != nil {
		return nil, err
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
		return nil, fmt.Errorf("git: creating temporary storage dir: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(tmpDir)
	}()

	storer := filesystem.NewStorage(osfs.New(tmpDir), cache.NewObjectLRU(defaultObjectCacheBytes))

	repo, commitObj, err := c.fetchCommit(ctx, storer, opts, authMethod)
	if err != nil {
		return nil, err
	}
	_ = repo

	maxBytes := opts.MaxArchiveBytes
	if maxBytes <= 0 {
		maxBytes = oci.DefaultMaxArchiveBytes
	}

	files, err := collectTreeFiles(commitObj, opts.SparsePath, maxBytes)
	if err != nil {
		return nil, err
	}

	tarGz, digest, err := oci.PackFiles(files)
	if err != nil {
		return nil, fmt.Errorf("git: packing repository tree: %w", err)
	}

	return &FetchResult{
		Revision: commitObj.Hash.String(),
		Digest:   digest,
		Message:  firstCommitLine(commitObj.Message, 120),
		Author:   strings.TrimSpace(commitObj.Author.Name),
		TarGz:    tarGz,
		Size:     int64(len(tarGz)),
	}, nil
}

func firstCommitLine(msg string, maxRunes int) string {
	for _, line := range strings.Split(msg, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		runes := []rune(trimmed)
		if maxRunes > 3 && len(runes) > maxRunes {
			return string(runes[:maxRunes-3]) + "..."
		}
		return trimmed
	}
	return ""
}

func (c *Client) fetchCommit(
	ctx context.Context,
	storer *filesystem.Storage,
	opts FetchOptions,
	authMethod transport.AuthMethod,
) (*gogit.Repository, *object.Commit, error) {
	if commitSHA := strings.TrimSpace(opts.Commit); commitSHA != "" {
		repo, err := gogit.Init(storer, nil)
		if err != nil {
			return nil, nil, fmt.Errorf("git: initializing bare store: %w", err)
		}
		if _, err := repo.CreateRemote(&config.RemoteConfig{
			Name: "origin",
			URLs: []string{opts.URL},
		}); err != nil {
			return nil, nil, fmt.Errorf("git: adding remote origin: %w", err)
		}

		// Try shallow direct-SHA fetch first; fall back to fetching heads/tags when the server forbids raw SHA refspecs.
		shallowSpec := config.RefSpec(fmt.Sprintf("+%s:refs/kiln/target", commitSHA))
		err = repo.FetchContext(ctx, &gogit.FetchOptions{
			RemoteName: "origin",
			RefSpecs:   []config.RefSpec{shallowSpec},
			Depth:      1,
			Tags:       gogit.NoTags,
			Auth:       authMethod,
		})
		if err != nil && !errors.Is(err, gogit.NoErrAlreadyUpToDate) {
			err = repo.FetchContext(ctx, &gogit.FetchOptions{
				RemoteName: "origin",
				RefSpecs: []config.RefSpec{
					"+refs/heads/*:refs/remotes/origin/*",
					"+refs/tags/*:refs/tags/*",
				},
				Auth: authMethod,
			})
			if err != nil && !errors.Is(err, gogit.NoErrAlreadyUpToDate) {
				return nil, nil, fmt.Errorf("git: fetching commit %q from %q: %w", commitSHA, redactGitURL(opts.URL), err)
			}
		}

		commitObj, err := resolveCommitObject(repo, plumbing.NewHash(commitSHA))
		if err != nil {
			return nil, nil, fmt.Errorf("git: resolving commit %q: %w", commitSHA, err)
		}
		return repo, commitObj, nil
	}

	cloneOpts := &gogit.CloneOptions{
		URL:          opts.URL,
		Auth:         authMethod,
		Depth:        1,
		SingleBranch: true,
		Tags:         gogit.NoTags,
	}

	switch {
	case strings.TrimSpace(opts.Tag) != "":
		tag := strings.TrimPrefix(strings.TrimSpace(opts.Tag), "refs/tags/")
		cloneOpts.ReferenceName = plumbing.NewTagReferenceName(tag)
		cloneOpts.Tags = gogit.TagFollowing
	case strings.TrimSpace(opts.Branch) != "":
		branch := strings.TrimPrefix(strings.TrimSpace(opts.Branch), "refs/heads/")
		cloneOpts.ReferenceName = plumbing.NewBranchReferenceName(branch)
	}

	repo, err := gogit.CloneContext(ctx, storer, nil, cloneOpts)
	if err != nil {
		return nil, nil, fmt.Errorf("git: shallow clone %q: %w", redactGitURL(opts.URL), err)
	}

	headRef, err := repo.Head()
	if err != nil {
		return nil, nil, fmt.Errorf("git: reading cloned head: %w", err)
	}
	commitObj, err := resolveCommitObject(repo, headRef.Hash())
	if err != nil {
		return nil, nil, fmt.Errorf("git: resolving commit for head %s: %w", headRef.Hash(), err)
	}
	return repo, commitObj, nil
}

func redactGitURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return u.Redacted()
}

func resolveCommitObject(repo *gogit.Repository, hash plumbing.Hash) (*object.Commit, error) {
	if commit, err := repo.CommitObject(hash); err == nil {
		return commit, nil
	}
	// Unwrap annotated tag objects to their underlying commit.
	tagObj, err := repo.TagObject(hash)
	if err != nil {
		return nil, err
	}
	return tagObj.Commit()
}

func resolveRefHash(refs []*plumbing.Reference, target plumbing.ReferenceName) (string, error) {
	byName := make(map[plumbing.ReferenceName]*plumbing.Reference, len(refs))
	for _, ref := range refs {
		byName[ref.Name()] = ref
	}

	// For annotated tags, prefer peeled commit SHA (`refs/tags/<tag>^{}`) when advertised.
	if target.IsTag() {
		if peeled, ok := byName[plumbing.ReferenceName(string(target)+"^{}")]; ok && peeled.Type() == plumbing.HashReference {
			return peeled.Hash().String(), nil
		}
	}

	cur := byName[target]
	for hops := 0; cur != nil && cur.Type() == plumbing.SymbolicReference && hops < 5; hops++ {
		cur = byName[cur.Target()]
	}
	if cur != nil && cur.Type() == plumbing.HashReference {
		return cur.Hash().String(), nil
	}
	return "", fmt.Errorf("git: reference %q not found on remote", target)
}

func collectTreeFiles(commitObj *object.Commit, sparsePath string, maxBytes int64) (map[string][]byte, error) {
	rootTree, err := commitObj.Tree()
	if err != nil {
		return nil, fmt.Errorf("git: reading commit tree: %w", err)
	}

	prefix := normalizeSparsePath(sparsePath)
	walkTree := rootTree
	if prefix != "" {
		subTree, err := rootTree.Tree(prefix)
		if err != nil {
			return nil, fmt.Errorf("git: sparsePath %q not found in repository: %w", sparsePath, err)
		}
		walkTree = subTree
	}

	files := make(map[string][]byte)
	var totalBytes int64

	err = walkTree.Files().ForEach(func(f *object.File) error {
		// Only pack regular/executable files (skip symlinks and gitlinks/submodules).
		if f.Mode != filemode.Regular && f.Mode != filemode.Executable {
			return nil
		}
		baseName := path.Base(f.Name)
		if baseName == ".DS_Store" || strings.HasPrefix(f.Name, ".git/") || f.Name == ".git" {
			return nil
		}

		if f.Size < 0 || totalBytes+f.Size > maxBytes {
			return fmt.Errorf("%w: repository subtree exceeds %d bytes", oci.ErrArchiveTooLarge, maxBytes)
		}

		reader, err := f.Reader()
		if err != nil {
			return fmt.Errorf("git: opening blob %q: %w", f.Name, err)
		}
		data, readErr := io.ReadAll(io.LimitReader(reader, maxBytes-totalBytes+1))
		_ = reader.Close()
		if readErr != nil {
			return fmt.Errorf("git: reading blob %q: %w", f.Name, readErr)
		}
		totalBytes += int64(len(data))
		if totalBytes > maxBytes {
			return fmt.Errorf("%w: repository subtree exceeds %d bytes", oci.ErrArchiveTooLarge, maxBytes)
		}

		relPath := filepath.ToSlash(f.Name)
		if prefix != "" {
			relPath = path.Join(prefix, relPath)
		}
		files[relPath] = data
		return nil
	})
	if err != nil {
		return nil, err
	}

	return files, nil
}

func normalizeSparsePath(raw string) string {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" || cleaned == "." || cleaned == "./" || cleaned == "/" {
		return ""
	}
	cleaned = path.Clean(strings.TrimPrefix(filepath.ToSlash(cleaned), "./"))
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "." || cleaned == "" {
		return ""
	}
	return cleaned
}

func buildAuth(ctx context.Context, opts FetchOptions) (transport.AuthMethod, error) {
	if len(opts.SSHPrivateKey) > 0 {
		user := strings.TrimSpace(opts.SSHUser)
		if user == "" {
			user = "git"
		}
		pubKeys, err := gitssh.NewPublicKeys(user, opts.SSHPrivateKey, opts.SSHKeyPassword)
		if err != nil {
			return nil, fmt.Errorf("git: parsing ssh private key: %w", err)
		}
		switch {
		case len(opts.KnownHosts) > 0:
			cb, err := hostKeyCallbackFromBytes(opts.KnownHosts)
			if err != nil {
				return nil, err
			}
			pubKeys.HostKeyCallback = cb
		case opts.InsecureIgnoreHostKey:
			pubKeys.HostKeyCallback = gossh.InsecureIgnoreHostKey()
		default:
			return nil, fmt.Errorf("git: ssh known_hosts data is required when using ssh authentication")
		}
		return pubKeys, nil
	}

	if opts.Token != "" && opts.Username == "" && opts.Password == "" {
		return &githttp.TokenAuth{Token: opts.Token}, nil
	}
	if opts.Username != "" || opts.Password != "" {
		return &githttp.BasicAuth{
			Username: opts.Username,
			Password: opts.Password,
		}, nil
	}
	if opts.UseLocalAuth {
		return buildLocalAuth(ctx, opts)
	}
	return nil, nil
}

func hostKeyCallbackFromBytes(raw []byte) (gossh.HostKeyCallback, error) {
	tmpFile, err := os.CreateTemp("", "kiln-known-hosts-*")
	if err != nil {
		return nil, fmt.Errorf("git: creating temporary known_hosts file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() {
		_ = os.Remove(tmpPath)
	}()

	if _, err := tmpFile.Write(raw); err != nil {
		_ = tmpFile.Close()
		return nil, fmt.Errorf("git: writing temporary known_hosts: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return nil, fmt.Errorf("git: closing temporary known_hosts: %w", err)
	}
	cb, err := knownhosts.New(tmpPath)
	if err != nil {
		return nil, fmt.Errorf("git: parsing known_hosts: %w", err)
	}
	return cb, nil
}
