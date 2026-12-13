package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/magraef/kiln/internal/krmfn/registry"
	"github.com/magraef/kiln/internal/krmfn/wasm"
	"github.com/magraef/kiln/internal/source/oci"
	"github.com/spf13/pflag"
)

type wasmFlags struct {
	enable            bool
	wasmMap           []string
	allowedRegistries string
	requireDigest     bool
	timeout           time.Duration
	maxMemoryMB       uint32
	secretPolicy      string
	insecure          bool
}

func (f *wasmFlags) bind(fs *pflag.FlagSet) {
	def := wasm.DefaultCLIPolicy()
	fs.BoolVar(&f.enable, "wasm-enable", false, "Allow executing custom WASI KRM functions referenced in Kptfile")
	fs.StringArrayVar(&f.wasmMap, "wasm-map", nil, "Map a Kptfile function image URI to a local .wasm file (<image>=<path.wasm>)")
	fs.StringVar(&f.allowedRegistries, "wasm-allowed-registries", "*", "Comma-separated glob patterns of allowed remote WASM registries")
	fs.BoolVar(&f.requireDigest, "wasm-require-digest", def.RequireDigest, "Require @sha256:<digest> pinning on remote WASM function images")
	fs.DurationVar(&f.timeout, "wasm-timeout", def.Timeout, "Maximum execution duration per WASM KRM function invocation")
	fs.Uint32Var(&f.maxMemoryMB, "wasm-max-memory-mb", (def.MaxMemoryPages*64)/1024, "Maximum linear memory in MiB per WASM KRM function instance")
	fs.StringVar(&f.secretPolicy, "wasm-secret-policy", string(def.SecretPolicy), "Secret handling policy for WASM functions: redact | deny | allow")
	fs.BoolVar(&f.insecure, "wasm-insecure", false, "Allow plain HTTP when pulling remote WASM OCI artifacts")
}

// buildResolver returns a registry.Resolver (and a close function) when WASM is enabled
// or --wasm-map is provided; otherwise it returns (nil, noop, nil) with zero WASM overhead.
func (f *wasmFlags) buildResolver(ctx context.Context) (registry.Resolver, func(), error) {
	noop := func() {}
	if !f.enable && len(f.wasmMap) == 0 {
		return nil, noop, nil
	}

	localMap := map[string]string{}
	for _, entry := range f.wasmMap {
		img, filePath, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(img) == "" || strings.TrimSpace(filePath) == "" {
			return nil, noop, fmt.Errorf("invalid --wasm-map %q (expected <image>=<path.wasm>)", entry)
		}
		localMap[strings.TrimSpace(img)] = strings.TrimSpace(filePath)
	}

	secPolicy, err := wasm.ParseSecretPolicy(f.secretPolicy)
	if err != nil {
		return nil, noop, err
	}

	var allowed []string
	for _, part := range strings.Split(f.allowedRegistries, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			allowed = append(allowed, trimmed)
		}
	}

	policy := wasm.DefaultCLIPolicy()
	policy.Enabled = f.enable
	policy.AllowedRegistries = allowed
	policy.RequireDigest = f.requireDigest
	if f.timeout > 0 {
		policy.Timeout = f.timeout
	}
	if f.maxMemoryMB > 0 {
		policy.MaxMemoryPages = f.maxMemoryMB * 16 // 16 * 64 KiB = 1 MiB
	}
	policy.SecretPolicy = secPolicy

	wasmRes, err := wasm.NewResolver(ctx, wasm.ResolverOptions{
		Policy:   policy,
		LocalMap: localMap,
		ClientProvider: func(_ context.Context, _ string) (*oci.Client, error) {
			return oci.NewClient(oci.ClientOptions{
				PlainHTTP: f.insecure,
			}), nil
		},
	})
	if err != nil {
		return nil, noop, err
	}

	chain := registry.NewChainResolver(registry.Default(), wasmRes)
	cleanup := func() {
		_ = wasmRes.Close(context.Background())
	}
	return chain, cleanup, nil
}
