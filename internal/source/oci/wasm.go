package oci

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
)

const (
	// MediaTypeWasmArtifact is the OCI 1.1 artifactType for Kiln WASI KRM functions.
	MediaTypeWasmArtifact = "application/vnd.kiln.fn.wasm.v1"
	// MediaTypeWasmLayer is the media type for an uncompressed WebAssembly module layer.
	MediaTypeWasmLayer = "application/vnd.wasm.content.layer.v1+wasm"
	// MediaTypeWasmLayerGzip is the media type for a gzip-compressed WebAssembly module layer.
	MediaTypeWasmLayerGzip = "application/vnd.wasm.content.layer.v1+wasm+gzip"

	// AnnotationWasmFnName identifies the logical KRM function name.
	AnnotationWasmFnName = "dev.kiln.fn.name"
	// AnnotationWasmFnABI identifies the WASI KRM stdio ABI version.
	AnnotationWasmFnABI = "dev.kiln.fn.abi"
	// WasmABIVersionV1 is the standard WASI preview1 ResourceList stdin/stdout ABI.
	WasmABIVersionV1 = "wasi-p1-krm-v1"
)

var (
	// ErrInvalidWasmMagic is returned when pulled/pushed bytes do not begin with the WebAssembly magic header (\x00asm).
	ErrInvalidWasmMagic = errors.New("oci: invalid wasm binary (missing \\x00asm magic header)")
	// ErrWasmSizeExceeded is returned when a WASM artifact exceeds the configured byte limit.
	ErrWasmSizeExceeded = errors.New("oci: wasm module exceeds maximum allowed size")
)

var wasmMagicHeader = []byte{0x00, 0x61, 0x73, 0x6d}

// PushWasmOptions customizes OCI manifest metadata when pushing a WASI KRM function.
type PushWasmOptions struct {
	Name        string
	Revision    string
	Gzip        bool
	Annotations map[string]string
}

// PullWasmResult contains a verified pulled WebAssembly module and manifest metadata.
type PullWasmResult struct {
	Digest      string
	LayerDigest string
	Annotations map[string]string
	WasmBytes   []byte
	Size        int64
}

// ValidateWasmMagic verifies that raw starts with the WebAssembly binary magic header (\x00asm).
func ValidateWasmMagic(raw []byte) error {
	if len(raw) < len(wasmMagicHeader) || !bytes.Equal(raw[:4], wasmMagicHeader) {
		return ErrInvalidWasmMagic
	}
	return nil
}

// PushWasm pushes raw WebAssembly bytes as an OCI 1.1 WASM artifact to rawRef.
func (c *Client) PushWasm(ctx context.Context, wasmBytes []byte, rawRef string, opts PushWasmOptions) (*PushResult, error) {
	if err := ValidateWasmMagic(wasmBytes); err != nil {
		return nil, err
	}
	ref, err := ParseReference(rawRef)
	if err != nil {
		return nil, err
	}
	if ref.Reference == "" {
		return nil, fmt.Errorf("oci: reference %q must include a tag or digest", rawRef)
	}

	payload := wasmBytes
	mediaType := MediaTypeWasmLayer
	title := "function.wasm"
	if opts.Gzip {
		var gzBuf bytes.Buffer
		gzw, err := gzip.NewWriterLevel(&gzBuf, gzip.BestCompression)
		if err != nil {
			return nil, fmt.Errorf("oci: creating gzip writer: %w", err)
		}
		gzw.Header.ModTime = gzw.Header.ModTime.UTC()
		if _, err := gzw.Write(wasmBytes); err != nil {
			_ = gzw.Close()
			return nil, fmt.Errorf("oci: compressing wasm module: %w", err)
		}
		if err := gzw.Close(); err != nil {
			return nil, fmt.Errorf("oci: closing gzip writer: %w", err)
		}
		payload = gzBuf.Bytes()
		mediaType = MediaTypeWasmLayerGzip
		title = "function.wasm.gz"
	}

	repo, err := c.openRepository(ref)
	if err != nil {
		return nil, err
	}

	layerDigest := digest.FromBytes(payload)
	layerDesc := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    layerDigest,
		Size:      int64(len(payload)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: title,
		},
	}

	exists, err := repo.Blobs().Exists(ctx, layerDesc)
	if err != nil {
		return nil, fmt.Errorf("oci: checking wasm blob existence: %w", err)
	}
	if !exists {
		if err := repo.Blobs().Push(ctx, layerDesc, bytes.NewReader(payload)); err != nil {
			return nil, fmt.Errorf("oci: pushing wasm layer: %w", err)
		}
	}

	annotations := make(map[string]string, len(opts.Annotations)+4)
	for k, v := range opts.Annotations {
		annotations[k] = v
	}
	if opts.Name != "" {
		annotations[AnnotationWasmFnName] = opts.Name
	}
	annotations[AnnotationWasmFnABI] = WasmABIVersionV1
	if opts.Revision != "" {
		annotations[AnnotationRevision] = opts.Revision
	}
	if _, hasCreated := annotations[ocispec.AnnotationCreated]; !hasCreated {
		annotations[ocispec.AnnotationCreated] = "1970-01-01T00:00:00Z"
	}

	manifestDesc, err := oras.PackManifest(ctx, repo, oras.PackManifestVersion1_1, MediaTypeWasmArtifact, oras.PackManifestOptions{
		Layers:              []ocispec.Descriptor{layerDesc},
		ManifestAnnotations: annotations,
	})
	if err != nil {
		return nil, fmt.Errorf("oci: packing wasm manifest: %w", err)
	}
	if err := repo.Tag(ctx, manifestDesc, ref.Reference); err != nil {
		return nil, fmt.Errorf("oci: tagging wasm manifest %q: %w", ref.Reference, err)
	}

	return &PushResult{
		Reference:   ref.String(),
		Digest:      manifestDesc.Digest.String(),
		LayerDigest: layerDigest.String(),
		Size:        int64(len(payload)),
	}, nil
}

// PullWasm pulls, verifies, and optionally decompresses a WASI KRM function artifact from rawRef.
func (c *Client) PullWasm(ctx context.Context, rawRef string, maxBytes int64) (*PullWasmResult, error) {
	if maxBytes <= 0 {
		maxBytes = 16 << 20
	}
	ref, err := ParseReference(rawRef)
	if err != nil {
		return nil, err
	}
	if ref.Reference == "" {
		return nil, fmt.Errorf("oci: reference %q must include a tag or digest", rawRef)
	}

	repo, err := c.openRepository(ref)
	if err != nil {
		return nil, err
	}

	manifestDesc, rc, err := repo.Manifests().FetchReference(ctx, ref.Reference)
	if err != nil {
		return nil, fmt.Errorf("oci: fetching wasm manifest %q: %w", rawRef, err)
	}
	manifestBytes, err := io.ReadAll(io.LimitReader(rc, 4<<20))
	_ = rc.Close()
	if err != nil {
		return nil, fmt.Errorf("oci: reading wasm manifest %q: %w", rawRef, err)
	}

	var manifest ocispec.Manifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return nil, fmt.Errorf("oci: parsing wasm manifest %q: %w", rawRef, err)
	}

	var wasmLayer *ocispec.Descriptor
	for i := range manifest.Layers {
		mt := manifest.Layers[i].MediaType
		if mt == MediaTypeWasmLayer || mt == MediaTypeWasmLayerGzip {
			wasmLayer = &manifest.Layers[i]
			break
		}
	}
	if wasmLayer == nil {
		return nil, fmt.Errorf("oci: manifest %q contains no WASM layer (%s)", rawRef, MediaTypeWasmLayer)
	}
	if wasmLayer.Size > maxBytes && wasmLayer.MediaType == MediaTypeWasmLayer {
		return nil, fmt.Errorf("%w: layer size %d exceeds limit %d", ErrWasmSizeExceeded, wasmLayer.Size, maxBytes)
	}

	blobRC, err := repo.Blobs().Fetch(ctx, *wasmLayer)
	if err != nil {
		return nil, fmt.Errorf("oci: fetching wasm layer %s: %w", wasmLayer.Digest, err)
	}
	blobBytes, err := io.ReadAll(io.LimitReader(blobRC, maxBytes+1))
	_ = blobRC.Close()
	if err != nil {
		return nil, fmt.Errorf("oci: reading wasm layer %s: %w", wasmLayer.Digest, err)
	}
	if int64(len(blobBytes)) > maxBytes {
		return nil, fmt.Errorf("%w: blob exceeds limit %d bytes", ErrWasmSizeExceeded, maxBytes)
	}

	actualDigest := digest.FromBytes(blobBytes)
	if actualDigest != wasmLayer.Digest {
		return nil, fmt.Errorf("%w: expected %s, got %s", ErrDigestMismatch, wasmLayer.Digest, actualDigest)
	}

	wasmBytes := blobBytes
	if wasmLayer.MediaType == MediaTypeWasmLayerGzip {
		gzr, err := gzip.NewReader(bytes.NewReader(blobBytes))
		if err != nil {
			return nil, fmt.Errorf("oci: opening gzipped wasm layer: %w", err)
		}
		decompressed, err := io.ReadAll(io.LimitReader(gzr, maxBytes+1))
		_ = gzr.Close()
		if err != nil {
			return nil, fmt.Errorf("oci: decompressing wasm layer: %w", err)
		}
		if int64(len(decompressed)) > maxBytes {
			return nil, fmt.Errorf("%w: decompressed module exceeds limit %d bytes", ErrWasmSizeExceeded, maxBytes)
		}
		wasmBytes = decompressed
	}

	if err := ValidateWasmMagic(wasmBytes); err != nil {
		return nil, fmt.Errorf("oci: %q: %w", rawRef, err)
	}

	return &PullWasmResult{
		Digest:      manifestDesc.Digest.String(),
		LayerDigest: wasmLayer.Digest.String(),
		Annotations: manifest.Annotations,
		WasmBytes:   wasmBytes,
		Size:        int64(len(wasmBytes)),
	}, nil
}
