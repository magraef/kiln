package wasm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/magraef/kiln/internal/krmfn/registry"
	"github.com/magraef/kiln/internal/source/oci"
)

// ClientProvider constructs an OCI client for pulling a remote WASM artifact.
type ClientProvider func(ctx context.Context, image string) (*oci.Client, error)

// ResolvedSource carries per-image trust settings and an authenticated OCI client
// resolved dynamically (for example from a Kubernetes FunctionSource CRD).
type ResolvedSource struct {
	Client       *oci.Client
	SecretPolicy SecretPolicy
}

// SourceAuthorizer dynamically authorizes a remote WASM image URI and returns
// its configured OCI client and optional SecretPolicy override.
type SourceAuthorizer func(ctx context.Context, image string) (*ResolvedSource, error)

// ResolverOptions configures a WASM KRM function Resolver.
type ResolverOptions struct {
	Policy           Policy
	CacheDir         string
	LocalMap         map[string]string // image (or normalized base) -> local .wasm file path
	ClientProvider   ClientProvider
	SourceAuthorizer SourceAuthorizer
	Logger           *slog.Logger
}

// Resolver implements registry.Resolver by resolving Kptfile function images to
// sandboxed wazero Processors backed by local --wasm-map files or OCI WASM artifacts.
type Resolver struct {
	policy           Policy
	runtime          *Runtime
	cacheDir         string
	localMap         map[string]string
	clientProvider   ClientProvider
	sourceAuthorizer SourceAuthorizer
	logger           *slog.Logger

	mu       sync.Mutex
	inflight map[string]*pullCall
}

type pullCall struct {
	done      chan struct{}
	digest    string
	wasmBytes []byte
	err       error
}

// NewResolver constructs a WASM Resolver and initializes its shared wazero Runtime.
func NewResolver(ctx context.Context, opts ResolverOptions) (*Resolver, error) {
	policy := opts.Policy.Normalize()
	rt, err := NewRuntime(ctx, policy, opts.CacheDir)
	if err != nil {
		return nil, err
	}

	localMap := make(map[string]string, len(opts.LocalMap))
	for k, v := range opts.LocalMap {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			localMap[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}

	cp := opts.ClientProvider
	if cp == nil {
		cp = func(_ context.Context, _ string) (*oci.Client, error) {
			return oci.NewClient(oci.ClientOptions{}), nil
		}
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	return &Resolver{
		policy:           policy,
		runtime:          rt,
		cacheDir:         opts.CacheDir,
		localMap:         localMap,
		clientProvider:   cp,
		sourceAuthorizer: opts.SourceAuthorizer,
		logger:           logger,
		inflight:         map[string]*pullCall{},
	}, nil
}

// Close releases the underlying wazero Runtime and compilation cache.
func (r *Resolver) Close(ctx context.Context) error {
	if r == nil || r.runtime == nil {
		return nil
	}
	return r.runtime.Close(ctx)
}

// ResolveContext implements registry.Resolver.
func (r *Resolver) ResolveContext(ctx context.Context, image string) (registry.ContextProcessor, error) {
	if localPath, ok := r.lookupLocal(image); ok {
		raw, err := os.ReadFile(localPath)
		if err != nil {
			return nil, fmt.Errorf("wasm: reading local mapped module %q for %q: %w", localPath, image, err)
		}
		if int64(len(raw)) > r.policy.MaxWasmBytes {
			return nil, fmt.Errorf("wasm: local module %q exceeds limit %d bytes", localPath, r.policy.MaxWasmBytes)
		}
		if err := oci.ValidateWasmMagic(raw); err != nil {
			return nil, fmt.Errorf("wasm: local module %q: %w", localPath, err)
		}
		sum := sha256.Sum256(raw)
		digest := "sha256:" + hex.EncodeToString(sum[:])
		return NewProcessor(r.runtime, image, digest, raw), nil
	}

	var (
		clientOverride *oci.Client
		secretPolicy   SecretPolicy
	)
	if r.sourceAuthorizer != nil {
		resolved, err := r.sourceAuthorizer(ctx, image)
		if err != nil {
			r.logger.Warn("wasm function denied by source authorizer", "image", image, "reason", err.Error())
			observeExecution(image, "policy_denied", 0)
			return nil, err
		}
		if resolved != nil {
			clientOverride = resolved.Client
			secretPolicy = resolved.SecretPolicy
		}
	} else {
		if err := r.policy.CheckImage(image); err != nil {
			r.logger.Warn("wasm function denied by policy", "image", image, "reason", err.Error())
			observeExecution(image, "policy_denied", 0)
			return nil, err
		}
	}

	digest, wasmBytes, err := r.pullWithCache(ctx, image, clientOverride)
	if err != nil {
		return nil, err
	}
	return NewProcessor(r.runtime, image, digest, wasmBytes).WithSecretPolicy(secretPolicy), nil
}

func (r *Resolver) lookupLocal(image string) (string, bool) {
	if len(r.localMap) == 0 {
		return "", false
	}
	if p, ok := r.localMap[strings.TrimSpace(image)]; ok {
		return p, true
	}
	base := registry.NormalizeImageBase(image)
	if p, ok := r.localMap[base]; ok {
		return p, true
	}
	return "", false
}

func (r *Resolver) pullWithCache(ctx context.Context, image string, clientOverride *oci.Client) (string, []byte, error) {
	// If pinned by @sha256:<hex>, check L2 disk blob cache before making any network request.
	if pinnedHex := extractPinnedDigestHex(image); pinnedHex != "" && r.cacheDir != "" {
		blobPath := filepath.Join(r.cacheDir, "wasm-blobs", pinnedHex)
		if raw, err := os.ReadFile(blobPath); err == nil {
			if err := oci.ValidateWasmMagic(raw); err == nil {
				observeCache("disk", "hit")
				return "sha256:" + pinnedHex, raw, nil
			}
		}
		observeCache("disk", "miss")
	}

	r.mu.Lock()
	if call, ok := r.inflight[image]; ok {
		r.mu.Unlock()
		select {
		case <-call.done:
			return call.digest, call.wasmBytes, call.err
		case <-ctx.Done():
			return "", nil, ctx.Err()
		}
	}
	call := &pullCall{done: make(chan struct{})}
	r.inflight[image] = call
	r.mu.Unlock()

	var (
		client *oci.Client
		err    error
	)
	if clientOverride != nil {
		client = clientOverride
	} else {
		client, err = r.clientProvider(ctx, image)
	}
	if err == nil {
		var pulled *oci.PullWasmResult
		pulled, err = client.PullWasm(ctx, image, r.policy.MaxWasmBytes)
		if err == nil {
			call.digest = pulled.Digest
			call.wasmBytes = pulled.WasmBytes
			r.writeDiskBlob(pulled.Digest, pulled.WasmBytes)
			r.logger.Info("pulled wasm krm function", "image", image, "digest", pulled.Digest, "size_bytes", len(pulled.WasmBytes))
		}
	}
	call.err = err

	r.mu.Lock()
	delete(r.inflight, image)
	close(call.done)
	r.mu.Unlock()

	return call.digest, call.wasmBytes, call.err
}

func (r *Resolver) writeDiskBlob(digest string, data []byte) {
	if r.cacheDir == "" {
		return
	}
	hexDigest := strings.TrimPrefix(digest, "sha256:")
	if len(hexDigest) != 64 {
		return
	}
	dir := filepath.Join(r.cacheDir, "wasm-blobs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".blob-*")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	_ = os.Rename(tmpPath, filepath.Join(dir, hexDigest))
}

func extractPinnedDigestHex(image string) string {
	idx := strings.LastIndex(image, "@sha256:")
	if idx < 0 {
		return ""
	}
	hexPart := image[idx+len("@sha256:"):]
	if len(hexPart) != 64 {
		return ""
	}
	return strings.ToLower(hexPart)
}
