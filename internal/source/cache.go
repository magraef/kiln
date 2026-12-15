// Package source provides shared artifact caching and package source abstractions for kilnd.
package source

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/magraef/kiln/internal/source/oci"
)

const (
	// DefaultCacheMaxBytes bounds the on-disk/tmpfs artifact store (1 GiB).
	DefaultCacheMaxBytes int64 = 1 << 30
)

// ErrArtifactNotFound indicates the requested artifact digest is not in the local store.
var ErrArtifactNotFound = errors.New("source: artifact not found in cache")

type cacheEntry struct {
	digest         string
	path           string
	size           int64
	lastAccess     time.Time
	subpathDigests map[string]string
}

// ArtifactStore caches verified package tar.gz artifacts on disk/tmpfs keyed by sha256 digest
// with bounded LRU eviction so multiple PackageDeployments share one fetched source without heap bloat.
type ArtifactStore struct {
	mu       sync.Mutex
	dir      string
	maxBytes int64
	curBytes int64
	entries  map[string]*cacheEntry
}

// NewArtifactStore creates an ArtifactStore rooted at dir with a maximum byte capacity.
func NewArtifactStore(dir string, maxBytes int64) (*ArtifactStore, error) {
	if dir == "" {
		return nil, fmt.Errorf("source: cache directory must be non-empty")
	}
	if maxBytes <= 0 {
		maxBytes = DefaultCacheMaxBytes
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("source: creating artifact cache dir %q: %w", dir, err)
	}
	return &ArtifactStore{
		dir:      dir,
		maxBytes: maxBytes,
		entries:  make(map[string]*cacheEntry),
	}, nil
}

// Has reports whether an artifact for digest is currently stored and readable.
func (s *ArtifactStore) Has(digest string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	entry, ok := s.entries[digest]
	if !ok {
		return false
	}
	if _, err := os.Stat(entry.path); err != nil {
		delete(s.entries, digest)
		s.curBytes -= entry.size
		return false
	}
	entry.lastAccess = time.Now()
	return true
}

// Put writes a package tar.gz artifact atomically under digest and evicts least-recently-used entries if needed.
func (s *ArtifactStore) Put(digest string, data []byte) error {
	if digest == "" {
		return fmt.Errorf("source: digest must be non-empty")
	}
	if int64(len(data)) > s.maxBytes {
		return fmt.Errorf("source: artifact size %d exceeds cache capacity %d", len(data), s.maxBytes)
	}

	if s == nil || s.dir == "" {
		return errors.New("source: artifact store is not initialized")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.entries == nil {
		s.entries = make(map[string]*cacheEntry)
	}
	if s.maxBytes <= 0 {
		s.maxBytes = DefaultCacheMaxBytes
	}

	if existing, ok := s.entries[digest]; ok {
		existing.lastAccess = time.Now()
		return nil
	}

	fileName := safeDigestFileName(digest)
	finalPath := filepath.Join(s.dir, fileName)
	tmpPath := finalPath + ".tmp"

	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		return fmt.Errorf("source: writing artifact temp file: %w", err)
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("source: committing artifact file: %w", err)
	}

	entry := &cacheEntry{
		digest:     digest,
		path:       finalPath,
		size:       int64(len(data)),
		lastAccess: time.Now(),
	}
	s.entries[digest] = entry
	s.curBytes += entry.size
	s.evictLocked(digest)
	return nil
}

// Get reads a cached artifact's raw tar.gz bytes.
func (s *ArtifactStore) Get(digest string) ([]byte, error) {
	s.mu.Lock()
	entry, ok := s.entries[digest]
	if !ok {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrArtifactNotFound, digest)
	}
	entry.lastAccess = time.Now()
	p := entry.path
	s.mu.Unlock()

	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrArtifactNotFound, digest)
		}
		return nil, fmt.Errorf("source: reading cached artifact %s: %w", digest, err)
	}
	return data, nil
}

// OpenFS unpacks a cached tar.gz artifact into an in-memory fs.FS ready for pkgmodel.LoadPackageFromFS.
func (s *ArtifactStore) OpenFS(digest string) (fs.FS, error) {
	return s.OpenSubFS(digest, "")
}

// OpenSubFS streams a cached tar.gz artifact from disk and unpacks only entries under subpath
// into an in-memory fs.FS, avoiding holding the full archive or unrelated packages in memory.
func (s *ArtifactStore) OpenSubFS(digest, subpath string) (resFS fs.FS, retErr error) {
	s.mu.Lock()
	entry, ok := s.entries[digest]
	if !ok {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrArtifactNotFound, digest)
	}
	entry.lastAccess = time.Now()
	p := entry.path
	s.mu.Unlock()

	f, err := os.Open(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrArtifactNotFound, digest)
		}
		return nil, fmt.Errorf("source: opening cached artifact %s: %w", digest, err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("source: closing cached artifact %s: %w", digest, closeErr))
		}
	}()

	return oci.UnpackSubpathToFS(f, subpath, 0)
}

// SubpathDigest returns a deterministic sha256 content digest for files under subpath within the
// cached tar.gz artifact, memoized per (digest, subpath) for the lifetime of the cache entry.
func (s *ArtifactStore) SubpathDigest(digest, subpath string) (subDigest string, retErr error) {
	cacheKey := strings.TrimSpace(subpath)

	s.mu.Lock()
	entry, ok := s.entries[digest]
	if !ok {
		s.mu.Unlock()
		return "", fmt.Errorf("%w: %s", ErrArtifactNotFound, digest)
	}
	entry.lastAccess = time.Now()
	if cached, hit := entry.subpathDigests[cacheKey]; hit {
		s.mu.Unlock()
		return cached, nil
	}
	p := entry.path
	s.mu.Unlock()

	f, err := os.Open(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%w: %s", ErrArtifactNotFound, digest)
		}
		return "", fmt.Errorf("source: opening cached artifact %s: %w", digest, err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("source: closing cached artifact %s: %w", digest, closeErr))
		}
	}()

	h, err := oci.HashSubpath(f, subpath, 0)
	if err != nil {
		return "", err
	}

	s.mu.Lock()
	if current, exists := s.entries[digest]; exists {
		if current.subpathDigests == nil {
			current.subpathDigests = make(map[string]string)
		}
		current.subpathDigests[cacheKey] = h
	}
	s.mu.Unlock()

	return h, nil
}

func (s *ArtifactStore) evictLocked(keepDigest string) {
	if s.curBytes <= s.maxBytes {
		return
	}

	candidates := make([]*cacheEntry, 0, len(s.entries))
	for k, e := range s.entries {
		if k == keepDigest {
			continue
		}
		candidates = append(candidates, e)
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].lastAccess.Before(candidates[j].lastAccess)
	})

	for _, victim := range candidates {
		if s.curBytes <= s.maxBytes {
			break
		}
		_ = os.Remove(victim.path)
		delete(s.entries, victim.digest)
		s.curBytes -= victim.size
	}
}

func safeDigestFileName(digest string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(digest)))
	return hex.EncodeToString(sum[:]) + ".tar.gz"
}
