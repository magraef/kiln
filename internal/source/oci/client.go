package oci

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/registry"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
)

// ClientOptions configures an OCI package registry Client.
type ClientOptions struct {
	PlainHTTP       bool
	Username        string
	Password        string
	Token           string
	HTTPClient      *http.Client
	MaxArchiveBytes int64
}

// PushOptions customizes OCI manifest metadata during Push.
type PushOptions struct {
	PackageName string
	Revision    string
	Annotations map[string]string
}

// PushResult summarizes a completed OCI package push.
type PushResult struct {
	Reference   string
	Digest      string
	LayerDigest string
	Size        int64
}

// PullResult contains a verified pulled package archive and manifest metadata.
type PullResult struct {
	Digest      string
	Revision    string
	Annotations map[string]string
	TarGz       []byte
	Size        int64
}

// Client pushes, resolves, and pulls Kiln Kpt packages against OCI registries.
type Client struct {
	opts ClientOptions
}

// NewClient constructs an OCI package registry Client.
func NewClient(opts ClientOptions) *Client {
	if opts.MaxArchiveBytes <= 0 {
		opts.MaxArchiveBytes = DefaultMaxArchiveBytes
	}
	return &Client{opts: opts}
}

// ParseReference strips an optional `oci://` scheme and parses an OCI reference.
func ParseReference(raw string) (registry.Reference, error) {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.TrimPrefix(trimmed, "oci://")
	ref, err := registry.ParseReference(trimmed)
	if err != nil {
		return registry.Reference{}, fmt.Errorf("oci: parsing reference %q: %w", raw, err)
	}
	return ref, nil
}

// Push packs dir deterministically and pushes it as an OCI artifact to rawRef.
func (c *Client) Push(ctx context.Context, dir, rawRef string, opts PushOptions) (*PushResult, error) {
	ref, err := ParseReference(rawRef)
	if err != nil {
		return nil, err
	}
	if ref.Reference == "" {
		return nil, fmt.Errorf("oci: reference %q must include a tag or digest", rawRef)
	}

	tarGz, _, err := PackDir(dir)
	if err != nil {
		return nil, err
	}

	repo, err := c.openRepository(ref)
	if err != nil {
		return nil, err
	}

	layerDigest := digest.FromBytes(tarGz)
	layerDesc := ocispec.Descriptor{
		MediaType: MediaTypePackageLayer,
		Digest:    layerDigest,
		Size:      int64(len(tarGz)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "package.tar.gz",
		},
	}

	exists, err := repo.Blobs().Exists(ctx, layerDesc)
	if err != nil {
		return nil, fmt.Errorf("oci: checking blob existence: %w", err)
	}
	if !exists {
		if err := repo.Blobs().Push(ctx, layerDesc, bytes.NewReader(tarGz)); err != nil {
			return nil, fmt.Errorf("oci: pushing package layer: %w", err)
		}
	}

	annotations := make(map[string]string, len(opts.Annotations)+3)
	for k, v := range opts.Annotations {
		annotations[k] = v
	}
	if opts.PackageName != "" {
		annotations[AnnotationPackageName] = opts.PackageName
	}
	if opts.Revision != "" {
		annotations[AnnotationRevision] = opts.Revision
	}
	if _, hasCreated := annotations[ocispec.AnnotationCreated]; !hasCreated {
		// Fixed timestamp ensures reproducible manifest digests for identical package contents.
		annotations[ocispec.AnnotationCreated] = "1970-01-01T00:00:00Z"
	}

	manifestDesc, err := oras.PackManifest(ctx, repo, oras.PackManifestVersion1_1, MediaTypePackageArtifact, oras.PackManifestOptions{
		Layers:              []ocispec.Descriptor{layerDesc},
		ManifestAnnotations: annotations,
	})
	if err != nil {
		return nil, fmt.Errorf("oci: packing and pushing manifest: %w", err)
	}

	if ref.Reference != "" && ref.Reference != manifestDesc.Digest.String() {
		if err := repo.Tag(ctx, manifestDesc, ref.Reference); err != nil {
			return nil, fmt.Errorf("oci: tagging manifest %q: %w", ref.Reference, err)
		}
	}

	return &PushResult{
		Reference:   fmt.Sprintf("%s/%s@%s", ref.Registry, ref.Repository, manifestDesc.Digest.String()),
		Digest:      manifestDesc.Digest.String(),
		LayerDigest: layerDigest.String(),
		Size:        int64(len(tarGz)),
	}, nil
}

// ResolveDigest performs a lightweight manifest HEAD/resolve check and returns the manifest digest.
func (c *Client) ResolveDigest(ctx context.Context, rawRef string) (string, error) {
	ref, err := ParseReference(rawRef)
	if err != nil {
		return "", err
	}
	if ref.Reference == "" {
		ref.Reference = "latest"
	}

	repo, err := c.openRepository(ref)
	if err != nil {
		return "", err
	}
	desc, err := repo.Resolve(ctx, ref.Reference)
	if err != nil {
		return "", fmt.Errorf("oci: resolving %q: %w", rawRef, err)
	}
	return desc.Digest.String(), nil
}

// Pull fetches and strictly verifies a Kiln package artifact from rawRef.
func (c *Client) Pull(ctx context.Context, rawRef string) (*PullResult, error) {
	ref, err := ParseReference(rawRef)
	if err != nil {
		return nil, err
	}
	if ref.Reference == "" {
		ref.Reference = "latest"
	}

	repo, err := c.openRepository(ref)
	if err != nil {
		return nil, err
	}

	manifestDesc, rc, err := repo.FetchReference(ctx, ref.Reference)
	if err != nil {
		return nil, fmt.Errorf("oci: fetching manifest %q: %w", rawRef, err)
	}
	manifestBytes, readErr := io.ReadAll(io.LimitReader(rc, 4<<20))
	_ = rc.Close()
	if readErr != nil {
		return nil, fmt.Errorf("oci: reading manifest %q: %w", rawRef, readErr)
	}
	if actualDigest := digest.FromBytes(manifestBytes); actualDigest != manifestDesc.Digest {
		return nil, fmt.Errorf("%w: manifest expected %s, got %s", ErrDigestMismatch, manifestDesc.Digest, actualDigest)
	}

	var manifest ocispec.Manifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return nil, fmt.Errorf("oci: unmarshaling manifest: %w", err)
	}
	if len(manifest.Layers) == 0 {
		return nil, fmt.Errorf("oci: manifest %s contains no layers", manifestDesc.Digest)
	}

	layerDesc := manifest.Layers[0]
	for _, candidate := range manifest.Layers {
		if candidate.MediaType == MediaTypePackageLayer {
			layerDesc = candidate
			break
		}
	}

	blobRC, err := repo.Blobs().Fetch(ctx, layerDesc)
	if err != nil {
		return nil, fmt.Errorf("oci: fetching layer %s: %w", layerDesc.Digest, err)
	}
	tarGz, err := io.ReadAll(io.LimitReader(blobRC, c.opts.MaxArchiveBytes+1))
	_ = blobRC.Close()
	if err != nil {
		return nil, fmt.Errorf("oci: reading layer %s: %w", layerDesc.Digest, err)
	}
	if int64(len(tarGz)) > c.opts.MaxArchiveBytes {
		return nil, fmt.Errorf("%w: compressed blob exceeds %d bytes", ErrArchiveTooLarge, c.opts.MaxArchiveBytes)
	}
	if actualLayerDigest := digest.FromBytes(tarGz); actualLayerDigest != layerDesc.Digest {
		return nil, fmt.Errorf("%w: layer expected %s, got %s", ErrDigestMismatch, layerDesc.Digest, actualLayerDigest)
	}

	rev := manifest.Annotations[AnnotationRevision]
	if rev == "" {
		rev = manifestDesc.Digest.String()
	}

	return &PullResult{
		Digest:      manifestDesc.Digest.String(),
		Revision:    rev,
		Annotations: manifest.Annotations,
		TarGz:       tarGz,
		Size:        int64(len(tarGz)),
	}, nil
}

func (c *Client) openRepository(ref registry.Reference) (*remote.Repository, error) {
	repo, err := remote.NewRepository(fmt.Sprintf("%s/%s", ref.Registry, ref.Repository))
	if err != nil {
		return nil, fmt.Errorf("oci: opening repository %s/%s: %w", ref.Registry, ref.Repository, err)
	}
	repo.PlainHTTP = c.opts.PlainHTTP

	authClient := &auth.Client{
		Client: c.opts.HTTPClient,
		Cache:  auth.NewCache(),
	}
	if c.opts.Username != "" || c.opts.Password != "" || c.opts.Token != "" {
		cred := auth.Credential{
			Username:     c.opts.Username,
			Password:     c.opts.Password,
			RefreshToken: c.opts.Token,
		}
		if c.opts.Token != "" && c.opts.Username == "" && c.opts.Password == "" {
			cred = auth.Credential{AccessToken: c.opts.Token}
		}
		authClient.Credential = auth.StaticCredential(ref.Registry, cred)
	}
	repo.Client = authClient
	return repo, nil
}
