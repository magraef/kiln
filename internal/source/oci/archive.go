// Package oci implements deterministic Kpt package archiving and OCI registry push/pull operations.
package oci

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"testing/fstest"
	"time"
)

const (
	// MediaTypePackageLayer is the OCI layer media type for packed Kiln Kpt packages.
	MediaTypePackageLayer = "application/vnd.kiln.package.v1+tar+gzip"
	// MediaTypePackageArtifact is the OCI artifact type for Kiln Kpt package manifests.
	MediaTypePackageArtifact = "application/vnd.kiln.package.v1"
	// AnnotationPackageName records the Kpt package name on the OCI manifest.
	AnnotationPackageName = "dev.kiln.package.name"
	// AnnotationRevision records the source revision on the OCI manifest.
	AnnotationRevision = "org.opencontainers.image.revision"

	// DefaultMaxArchiveBytes limits uncompressed package archive expansion to protect memory.
	DefaultMaxArchiveBytes int64 = 32 << 20 // 32 MiB
)

var (
	// ErrInvalidArchivePath indicates a tar entry contains an unsafe or path-traversing path.
	ErrInvalidArchivePath = errors.New("oci: invalid archive path")
	// ErrArchiveTooLarge indicates a package archive exceeded the configured byte limit.
	ErrArchiveTooLarge = errors.New("oci: archive exceeds maximum allowed size")
	// ErrDigestMismatch indicates pulled content failed SHA-256 verification.
	ErrDigestMismatch = errors.New("oci: content digest mismatch")
)

// PackDir packs a Kpt package directory into a deterministic tar.gz byte slice
// (sorted paths, zeroed timestamps, normalized ownership/mode) and returns the archive
// along with its sha256 digest string (`sha256:<hex>`).
func PackDir(dir string) ([]byte, string, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, "", fmt.Errorf("oci: stating package dir %q: %w", dir, err)
	}
	if !info.IsDir() {
		return nil, "", fmt.Errorf("oci: %q is not a directory", dir)
	}

	var relPaths []string
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == dir {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if name == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if name == ".DS_Store" {
			return nil
		}
		// Only pack regular files (skip symlinks/sockets/devices to keep artifacts hermetic).
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		relPaths = append(relPaths, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, "", fmt.Errorf("oci: walking package dir %q: %w", dir, err)
	}

	files := make(map[string][]byte, len(relPaths))
	for _, rel := range relPaths {
		fullPath := filepath.Join(dir, filepath.FromSlash(rel))
		data, err := os.ReadFile(fullPath)
		if err != nil {
			return nil, "", fmt.Errorf("oci: reading %q: %w", rel, err)
		}
		files[rel] = data
	}

	return PackFiles(files)
}

// PackFiles packs a map of slash-separated relative paths to file contents into a deterministic
// tar.gz byte slice (sorted paths, zeroed timestamps, normalized mode) and returns the archive
// alongside its sha256 digest (`sha256:<hex>`).
func PackFiles(files map[string][]byte) ([]byte, string, error) {
	paths := make([]string, 0, len(files))
	for p := range files {
		cleaned, err := cleanArchivePath(p)
		if err != nil {
			return nil, "", err
		}
		if cleaned == "" {
			continue
		}
		paths = append(paths, cleaned)
	}
	sort.Strings(paths)

	var buf bytes.Buffer
	gw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, "", fmt.Errorf("oci: creating gzip writer: %w", err)
	}
	gw.Header.ModTime = time.Unix(0, 0).UTC()
	gw.Header.OS = 255
	gw.Header.Name = ""

	tw := tar.NewWriter(gw)
	epoch := time.Unix(0, 0).UTC()

	for _, rel := range paths {
		data := files[rel]
		if data == nil {
			// Handle keys that had leading "./" before cleanArchivePath normalization.
			data = files["./"+rel]
		}
		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     rel,
			Size:     int64(len(data)),
			Mode:     0o644,
			ModTime:  epoch,
			Format:   tar.FormatPAX,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			_ = tw.Close()
			_ = gw.Close()
			return nil, "", fmt.Errorf("oci: writing tar header %q: %w", rel, err)
		}
		if _, err := tw.Write(data); err != nil {
			_ = tw.Close()
			_ = gw.Close()
			return nil, "", fmt.Errorf("oci: writing tar entry %q: %w", rel, err)
		}
	}

	if err := tw.Close(); err != nil {
		_ = gw.Close()
		return nil, "", fmt.Errorf("oci: closing tar writer: %w", err)
	}
	if err := gw.Close(); err != nil {
		return nil, "", fmt.Errorf("oci: closing gzip writer: %w", err)
	}

	archiveBytes := buf.Bytes()
	sum := sha256.Sum256(archiveBytes)
	return archiveBytes, "sha256:" + hex.EncodeToString(sum[:]), nil
}

// UnpackToFS decompresses a tar.gz package archive strictly in memory into an fs.FS,
// enforcing bounded decompression size and path-traversal safety.
func UnpackToFS(tarGz []byte, maxBytes int64) (fs.FS, error) {
	return UnpackSubpathToFS(bytes.NewReader(tarGz), "", maxBytes)
}

// UnpackSubpathToFS streams a tar.gz package archive from r and materializes only
// entries under subpath (or all entries when subpath is empty/".") into an in-memory fs.FS.
// When subpath is non-empty, returned file paths are relative to subpath.
func UnpackSubpathToFS(r io.Reader, subpath string, maxBytes int64) (resFS fs.FS, retErr error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxArchiveBytes
	}

	prefix, err := normalizeSubpath(subpath)
	if err != nil {
		return nil, err
	}

	gr, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("oci: opening gzip archive: %w", err)
	}
	defer func() {
		if closeErr := gr.Close(); closeErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("oci: closing gzip archive: %w", closeErr))
		}
	}()

	// Allow tar header/padding overhead on the outer stream while strictly capping extracted payload bytes.
	limited := &io.LimitedReader{R: gr, N: maxBytes*2 + 64*1024}
	tr := tar.NewReader(limited)

	memFS := make(fstest.MapFS)
	var totalBytes int64

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if limited.N <= 0 {
				return nil, fmt.Errorf("%w: limit %d bytes", ErrArchiveTooLarge, maxBytes)
			}
			return nil, fmt.Errorf("oci: reading tar archive: %w", err)
		}

		cleanPath, err := cleanArchivePath(hdr.Name)
		if err != nil {
			return nil, err
		}
		if cleanPath == "" {
			continue
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			continue
		case tar.TypeReg, tar.TypeRegA:
			relPath := cleanPath
			if prefix != "" {
				if !strings.HasPrefix(cleanPath, prefix+"/") {
					continue
				}
				relPath = strings.TrimPrefix(cleanPath, prefix+"/")
				if relPath == "" {
					continue
				}
			}
			if hdr.Size < 0 || totalBytes+hdr.Size > maxBytes {
				return nil, fmt.Errorf("%w: limit %d bytes", ErrArchiveTooLarge, maxBytes)
			}
			data, err := io.ReadAll(io.LimitReader(tr, maxBytes-totalBytes+1))
			if err != nil {
				if limited.N <= 0 {
					return nil, fmt.Errorf("%w: limit %d bytes", ErrArchiveTooLarge, maxBytes)
				}
				return nil, fmt.Errorf("oci: reading archive entry %q: %w", cleanPath, err)
			}
			totalBytes += int64(len(data))
			if totalBytes > maxBytes {
				return nil, fmt.Errorf("%w: limit %d bytes", ErrArchiveTooLarge, maxBytes)
			}
			memFS[relPath] = &fstest.MapFile{
				Data: data,
				Mode: 0o644,
			}
		default:
			return nil, fmt.Errorf("%w: unsupported tar entry type %q for %q", ErrInvalidArchivePath, hdr.Typeflag, hdr.Name)
		}
	}

	return memFS, nil
}

// HashSubpath streams a tar.gz archive from r and computes a deterministic sha256 digest over
// the relative paths and file contents under subpath (or all files when subpath is empty/".")
// without holding unpacked file contents in memory.
func HashSubpath(r io.Reader, subpath string, maxBytes int64) (digest string, retErr error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxArchiveBytes
	}

	prefix, err := normalizeSubpath(subpath)
	if err != nil {
		return "", err
	}

	gr, err := gzip.NewReader(r)
	if err != nil {
		return "", fmt.Errorf("oci: opening gzip archive: %w", err)
	}
	defer func() {
		if closeErr := gr.Close(); closeErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("oci: closing gzip archive: %w", closeErr))
		}
	}()

	limited := &io.LimitedReader{R: gr, N: maxBytes*2 + 64*1024}
	tr := tar.NewReader(limited)

	type entryDigest struct {
		path   string
		shaHex string
	}
	var hashed []entryDigest
	var totalBytes int64

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if limited.N <= 0 {
				return "", fmt.Errorf("%w: limit %d bytes", ErrArchiveTooLarge, maxBytes)
			}
			return "", fmt.Errorf("oci: reading tar archive: %w", err)
		}

		cleanPath, err := cleanArchivePath(hdr.Name)
		if err != nil {
			return "", err
		}
		if cleanPath == "" {
			continue
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			continue
		case tar.TypeReg, tar.TypeRegA:
			relPath := cleanPath
			if prefix != "" {
				if !strings.HasPrefix(cleanPath, prefix+"/") {
					continue
				}
				relPath = strings.TrimPrefix(cleanPath, prefix+"/")
				if relPath == "" {
					continue
				}
			}
			if hdr.Size < 0 || totalBytes+hdr.Size > maxBytes {
				return "", fmt.Errorf("%w: limit %d bytes", ErrArchiveTooLarge, maxBytes)
			}
			fh := sha256.New()
			n, err := io.Copy(fh, io.LimitReader(tr, maxBytes-totalBytes+1))
			if err != nil {
				if limited.N <= 0 {
					return "", fmt.Errorf("%w: limit %d bytes", ErrArchiveTooLarge, maxBytes)
				}
				return "", fmt.Errorf("oci: hashing archive entry %q: %w", cleanPath, err)
			}
			totalBytes += n
			if totalBytes > maxBytes {
				return "", fmt.Errorf("%w: limit %d bytes", ErrArchiveTooLarge, maxBytes)
			}
			hashed = append(hashed, entryDigest{
				path:   relPath,
				shaHex: hex.EncodeToString(fh.Sum(nil)),
			})
		default:
			return "", fmt.Errorf("%w: unsupported tar entry type %q for %q", ErrInvalidArchivePath, hdr.Typeflag, hdr.Name)
		}
	}

	sort.Slice(hashed, func(i, j int) bool {
		return hashed[i].path < hashed[j].path
	})

	tree := sha256.New()
	for _, e := range hashed {
		_, _ = tree.Write([]byte(e.path))
		_, _ = tree.Write([]byte{0})
		_, _ = tree.Write([]byte(e.shaHex))
		_, _ = tree.Write([]byte{'\n'})
	}
	return "sha256:" + hex.EncodeToString(tree.Sum(nil)), nil
}

func normalizeSubpath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "." || trimmed == "./" || trimmed == "/" {
		return "", nil
	}
	if strings.Contains(trimmed, "\\") {
		return "", fmt.Errorf("%w: %q", ErrInvalidArchivePath, raw)
	}
	cleaned := path.Clean(strings.TrimPrefix(trimmed, "./"))
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "" || cleaned == "." {
		return "", nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("%w: %q", ErrInvalidArchivePath, raw)
	}
	return cleaned, nil
}

// UnpackToDir extracts a tar.gz package archive safely to destDir.
func UnpackToDir(tarGz []byte, destDir string, maxBytes int64) error {
	fsys, err := UnpackToFS(tarGz, maxBytes)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return fmt.Errorf("oci: creating destination dir %q: %w", destDir, err)
	}

	return fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == "." || d.IsDir() {
			return nil
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		target := filepath.Join(destDir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fmt.Errorf("oci: creating parent dir for %q: %w", target, err)
		}
		if err := os.WriteFile(target, data, 0o644); err != nil {
			return fmt.Errorf("oci: writing %q: %w", target, err)
		}
		return nil
	})
}

func cleanArchivePath(raw string) (string, error) {
	if raw == "" || raw == "." || raw == "./" {
		return "", nil
	}
	if strings.HasPrefix(raw, "/") || strings.Contains(raw, "\\") {
		return "", fmt.Errorf("%w: %q", ErrInvalidArchivePath, raw)
	}
	cleaned := path.Clean(strings.TrimPrefix(raw, "./"))
	if cleaned == "." || cleaned == "" {
		return "", nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("%w: %q", ErrInvalidArchivePath, raw)
	}
	return cleaned, nil
}
