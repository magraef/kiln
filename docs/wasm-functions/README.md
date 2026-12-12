# Custom User KRM Functions with `wazero` — Design & Implementation Plan

This document specifies the architecture, security model, OCI packaging format, CLI/controller UX, and phased implementation plan for running custom user-authored KRM functions inside `kiln` and `kilnd` via [`wazero`](https://wazero.io/) (pure-Go WebAssembly).

---

## 1. Goals & Non-Goals

### Goals
1. **Zero containers, zero CGO:** Execute custom KRM mutators and validators in-process inside `kiln` and `kilnd` using `wazero`, preserving Kiln's single-static-binary architecture and [`cmd/kilnd/deps_test.go`](../../cmd/kilnd/deps_test.go) dependency isolation.
2. **100% KRM Functions Specification compatibility:** Custom WASM functions use standard `Kptfile` `pipeline.mutators` / `pipeline.validators` entries and the standard `ResourceList` YAML `stdin` → `stdout` contract. Any language compiling to `wasm32-wasip1` (Go `GOOS=wasip1 GOARCH=wasm`, TinyGo, Rust, Zig, etc.) works out of the box.
3. **CLI ↔ Controller parity:** `kiln render`, `kiln validate`, `kiln diff`, `kiln apply`, and `kilnd` reconciliation execute the exact same `wazero` runtime and policy semantics.
4. **Defense-in-depth sandboxing:** Strict capability isolation (no filesystem, no network, no host environment variables), hard CPU/time budgets, hard memory page limits, bounded stdio buffers, digest verification, and opt-in registry allowlisting in `kilnd`.
5. **Fast steady-state reconciliation:** Compile each WASM digest once (`wazero.CompiledModule`) and reuse across concurrent reconciles (~1–5 ms per invocation).
6. **First-class authoring workflow:** `kiln fn init`, `kiln fn build`, `kiln fn push`, local `--wasm-map` iteration, and `kiln fn pack` (bundling a `FeatureDefinition` into a standalone OCI/WASM function).

### Non-Goals
- Running arbitrary Linux OCI container images (Docker/containerd/DinD) inside `kilnd`.
- Providing host filesystem, Kubernetes API, or outbound network access to WASM KRM functions.
- Inventing a proprietary ABI when standard WASI `wasip1` + KRM `ResourceList` stdio suffices (a WIT/Component Model optimization can be evaluated later without breaking `wasip1` compatibility).

---

## 2. Architecture Overview

```mermaid
flowchart TB
    subgraph Kptfile["Kptfile Pipeline Step"]
        Step["fn.image + fn.configPath / fn.configMap + selectors"]
    end

    Step --> Runner["pipeline.Runner.executeFunction(ctx, fn, items, isValidator)"]
    Runner --> Resolver["registry.Resolver Chain"]

    Resolver --> Builtin{"Built-in Go Registry<br/>internal/krmfn/registry"}
    Builtin -- "hit (kiln-fn/*, kpt catalog)" --> GoProc["Compiled-in Go Processor<br/>(< 1 ms)"]

    Builtin -- "miss" --> WasmResolver["wasm.Resolver<br/>internal/krmfn/wasm"]
    WasmResolver --> Policy{"Policy Gate<br/>enabled, allowlist, digest"}
    Policy -- "denied" --> FailClosed["Fail Closed<br/>(PolicyError / ErrUnknownFunction)"]
    Policy -- "allowed" --> Loader{"Local Override (--wasm-map)<br/>or OCI Pull (oras-go/v2)"}
    Loader --> Cache{"CompiledModule Cache<br/>L1 LRU RAM + L2 Disk Cache<br/>(keyed by sha256 digest)"}
    Cache -- "miss (singleflight)" --> Compile["wazero.CompileModule"]
    Compile --> Cache
    Cache -- "hit" --> Sandbox["WASI Sandbox Instance<br/>stdin: ResourceList YAML<br/>stdout: ResourceList YAML<br/>no FS · no net · no env<br/>timeout + memory cap"]

    GoProc --> Result["Updated RNodes + framework.Results"]
    Sandbox --> Result
```

### Package Layout

```text
internal/
├── krmfn/
│   ├── registry/
│   │   ├── registry.go          # Add ContextProcessor, AdaptProcessor, FallbackResolver
│   │   └── registry_test.go
│   └── wasm/                    # NEW — pure-Go wazero sandboxed KRM function runtime
│       ├── policy.go            # Policy struct, glob allowlist matching, secret boundary rules
│       ├── runtime.go           # Shared wazero.Runtime lifecycle, memory/timeout config
│       ├── cache.go             # Digest-keyed L1 LRU CompiledModule cache + L2 compilation cache + singleflight
│       ├── loader.go            # OCI WASM puller (via internal/source/oci + oras-go/v2) & local --wasm-map
│       ├── processor.go         # ContextProcessor: ResourceList YAML <-> WASI stdio + exit code mapping
│       ├── resolver.go          # Implements registry.Resolver (policy -> loader -> cache -> processor)
│       ├── metrics.go           # Prometheus counters/histograms for kilnd observability
│       ├── wasm_test.go         # Unit, sandbox security, OCI, concurrency & benchmark tests
│       └── testdata/            # Tiny Go wasip1 test functions (mutator, validator, oom, loop, fs-escape)
├── pipeline/
│   └── runner.go                # Propagate ctx into registry.Resolver & ContextProcessor
├── source/oci/
│   ├── wasm.go                  # NEW — PushWasm / PullWasm reusing oras.land/oras-go/v2 & auth
│   └── wasm_test.go
└── cli/
    ├── fn.go                    # NEW — `kiln fn init|build|push|pack`
    ├── wasm_flags.go            # NEW — shared `--wasm-*` flags for render/validate/diff/apply
    └── ...
```

### Dependency Isolation Guarantee
`github.com/tetratelabs/wazero` has **zero transitive third-party dependencies** (Go stdlib only) and zero CGO. Importing `internal/krmfn/wasm` from `cmd/kilnd` keeps [`cmd/kilnd/deps_test.go`](../../cmd/kilnd/deps_test.go) green and adds ~2–3 MB to the static binary with zero runtime memory overhead when `--wasm-enable=false`.

---

## 3. Context-Aware Processor & Resolver Interfaces

Currently, [`registry.Registry.Resolve`](../../internal/krmfn/registry/registry.go) returns `framework.ResourceListProcessor` whose `Process(rl *framework.ResourceList) error` does not accept `context.Context`. WASM execution and OCI artifact pulls require `ctx` for timeouts, controller shutdown, and cancellation.

### 3.1 `internal/krmfn/registry` Changes

Add context-aware interfaces while keeping 100% backwards compatibility with existing `framework.ResourceListProcessor` implementations:

```go
// ContextProcessor processes a KRM ResourceList with cancellation and deadline support.
type ContextProcessor interface {
    ProcessContext(ctx context.Context, rl *framework.ResourceList) error
}

// ContextProcessorFunc adapts a function to ContextProcessor.
type ContextProcessorFunc func(ctx context.Context, rl *framework.ResourceList) error

func (f ContextProcessorFunc) ProcessContext(ctx context.Context, rl *framework.ResourceList) error {
    return f(ctx, rl)
}

// AdaptProcessor wraps a synchronous framework.ResourceListProcessor as a ContextProcessor.
func AdaptProcessor(p framework.ResourceListProcessor) ContextProcessor {
    return ContextProcessorFunc(func(ctx context.Context, rl *framework.ResourceList) error {
        if err := ctx.Err(); err != nil {
            return err
        }
        return p.Process(rl)
    })
}

// Resolver resolves a Kptfile function image URI to a ContextProcessor.
type Resolver interface {
    Resolve(ctx context.Context, image string) (ContextProcessor, error)
}
```

- Keep `Registry.Resolve(image string) (framework.ResourceListProcessor, error)` or add `Registry.ResolveContext(ctx context.Context, image string) (ContextProcessor, error)` and a `ChainResolver` (or `WithFallback(Resolver)` on `Registry`) that checks built-in Go processors first, then delegates misses to `wasm.Resolver`.
- Built-in Kiln and Kpt catalog functions (`kiln-fn/*`, `set-namespace`, `apply-setters`, etc.) **always** win in the built-in registry unless explicitly overridden in CLI dev mode via `--wasm-map`.

### 3.2 `internal/pipeline/runner.go` Changes

- Replace `registry *registry.Registry` with `resolver registry.Resolver` (defaulting to `registry.Default()`, keeping `WithRegistry(*registry.Registry)` intact and adding `WithResolver(registry.Resolver)`).
- Pass `ctx` into `executeFunction(ctx, fn, items, isValidator)`:
  ```go
  proc, err := r.resolver.Resolve(ctx, fn.Image)
  ...
  if err := proc.ProcessContext(ctx, rl); err != nil { ... }
  ```
- Respect `SecretPolicy` (see §6.3) before passing `rl.Items` into a non-built-in WASM processor when `secrets.HasEncryptedLocalConfigNodes` decrypted secrets earlier in `runPackageTree`.

---

## 4. WASM Execution Contract (KRM Functions over WASI `wasip1`)

### 4.1 Wire Format
The host (`internal/krmfn/wasm/processor.go`) serializes `*framework.ResourceList` into standard KRM YAML:

```yaml
apiVersion: config.kubernetes.io/v1
kind: ResourceList
items:
  - apiVersion: apps/v1
    kind: Deployment
    metadata:
      name: web-frontend
      annotations:
        config.kubernetes.io/path: deployment.yaml
        config.kubernetes.io/index: "0"
    spec: ...
functionConfig:
  apiVersion: v1
  kind: ConfigMap
  metadata:
    name: my-fn-config
  data: ...
```

Use `sigs.k8s.io/kustomize/kyaml/kio.ByteWriter` / `ByteReader` (or `framework.ResourceList.Read` / `Write` via `yaml.RNode`) so **YAML comments** (`HeadComment`, `LineComment`, `FootComment`, including `# kpt-set:` directives) and `config.kubernetes.io/path` / `index` annotations round-trip faithfully.

### 4.2 Execution & Error Semantics
1. Create a derived execution context: `execCtx, cancel := context.WithTimeout(ctx, policy.Timeout)`.
2. Instantiate the cached `wazero.CompiledModule` with a fresh `wazero.ModuleConfig`:
   - `WithStdin(bytes.NewReader(inputYAML))`
   - `WithStdout(newBoundedBuffer(policy.MaxOutputBytes))`
   - `WithStderr(newBoundedBuffer(policy.MaxStderrBytes))`
   - `WithArgs(fnName)` (single deterministic `argv[0]`, no host args)
   - `WithName("")` (anonymous instance so concurrent calls never collide in the runtime module registry)
   - `WithStartFunctions("_start")` (standard WASI command reactor)
   - **No** `WithFS`, **no** `WithEnv`, **no** `WithSysWalltime` (or fixed epoch if deterministic timestamps are desired; `WithRandSource` only if needed for non-crypto Go runtime startup — note: Go's `wasip1` runtime calls `random_get` during init for map hash seeding, so provide a bounded CSPRNG or deterministic seed via `WithRandSource`).
   - Note on Go `wasip1` runtime initialization: Go's standard library WASI startup calls `clock_time_get` and `random_get`. Enable only minimal `wasi_snapshot_preview1.MustInstantiate(ctx, rt)` host functions with **zero** FS preopens and **zero** env/network.
3. Inspect exit status & output:
   - If `execCtx.Err() == context.DeadlineExceeded` → return wrapped `ErrTimeout` (do not leak partial stdout).
   - If bounded stdout writer overflowed → return wrapped `ErrOutputLimitExceeded`.
   - If stdout contains a valid `ResourceList` YAML (even on non-zero WASI exit code, per the KRM Functions Spec and [`standalone.Wrap`](../../internal/krmfn/standalone/runner.go#L13-L34)):
     - Unmarshal `items` and `results` into `rl`.
     - If exit code != 0 and `rl.Results` has Error-severity items, return `nil` (letting `pipeline.Runner` collect all structured `ValidationError` results cleanly) OR return an error wrapping stderr if no structured `results` were emitted.
   - If stdout is empty/invalid YAML and exit code != 0 → return an error including the exit code and truncated `stderr`.
4. Always close the instantiated `api.Module` in `defer mod.Close(context.WithoutCancel(ctx))` so linear memory is released immediately.

### 4.3 Authoring Example (Go `wasip1`)

Any user can write a KRM function using the exact same Go SDK Kiln uses internally:

```go
package main

import (
    "os"

    "sigs.k8s.io/kustomize/kyaml/fn/framework"
    "sigs.k8s.io/kustomize/kyaml/fn/framework/command"
    "sigs.k8s.io/kustomize/kyaml/yaml"
)

func main() {
    var cfg struct {
        Data map[string]string `yaml:"data"`
    }
    p := framework.SimpleProcessor{
        Config: &cfg,
        Filter: kioFilterFunc(func(items []*yaml.RNode) ([]*yaml.RNode, error) {
            for _, item := range items {
                _ = item.PipeE(yaml.SetLabel("org.acme/managed-by", cfg.Data["team"]))
            }
            return items, nil
        }),
    }
    cmd := command.Build(p, command.StandaloneDisabled, false)
    if err := cmd.Execute(); err != nil {
        os.Exit(1)
    }
}
```

Compiled with:
```bash
GOOS=wasip1 GOARCH=wasm go build -trimpath -ldflags="-s -w" -o dist/fn.wasm .
```

*(TinyGo and Rust `wasm32-wasip1` modules work identically — they simply read YAML from `stdin` and write YAML to `stdout`.)*

---

## 5. OCI Artifact Specification & Distribution

Kiln already depends on `oras.land/oras-go/v2` in [`internal/source/oci/client.go`](../../internal/source/oci/client.go). We extend `internal/source/oci` rather than adding a second OCI library.

### 5.1 Media Types & Annotations (`internal/source/oci/wasm.go`)

Following the OCI 1.1 Artifact spec and ORAS WASM conventions:

| Field | Value |
|---|---|
| `artifactType` | `application/vnd.kiln.fn.wasm.v1` |
| Layer `mediaType` (uncompressed) | `application/vnd.wasm.content.layer.v1+wasm` |
| Layer `mediaType` (gzipped, optional) | `application/vnd.wasm.content.layer.v1+wasm+gzip` |
| Layer title annotation | `org.opencontainers.image.title: "function.wasm"` (or `"function.wasm.gz"`) |
| Manifest annotations | `dev.kiln.fn.name`, `dev.kiln.fn.abi: "wasi-p1-krm-v1"`, `org.opencontainers.image.revision` |

### 5.2 Pull & Verification Rules
1. Parse reference via `oci.ParseReference(image)` (stripping optional `oci://`).
2. Enforce `Policy.RequireDigest`: if `true`, reject any reference without an explicit `@sha256:<64-hex>` digest.
3. Resolve manifest descriptor (using cached tag→digest TTL only when `RequireDigest == false`, e.g. 5m, or always resolve digest directly when pinned).
4. Locate the single WASM layer (`application/vnd.wasm.content.layer.v1+wasm` or `+gzip`). Reject manifests with missing WASM layers or size exceeding `Policy.MaxWasmBytes` (default `16 MiB` uncompressed).
5. Stream blob with `io.LimitReader`, verify SHA-256 digest matches the layer descriptor (returning `oci.ErrDigestMismatch` on mismatch), and verify WASM magic header `\x00asm`.
6. Cache raw bytes on disk under `<cacheDir>/wasm-blobs/<sha256>` (atomic write + rename) and compiled code under `<cacheDir>/wasm-compiled/`.

### 5.3 Registry Authentication
- **`kiln` CLI:** Reuse standard Docker credential lookup (`~/.docker/config.json` / credential helpers) plus optional `--oci-username`, `--oci-password`, `--oci-token`, `--oci-plain-http`.
- **`kilnd` Controller:** Support cluster-level `--wasm-pull-secret=<namespace/name>` (read on demand via `mgr.GetAPIReader()`, never cached in informer memory, matching Kiln's cacheless Secret invariant in [`cmd/kilnd/main.go`](../../cmd/kilnd/main.go#L118-L123)) and/or per-`PackageSource` registry credentials in a future iteration.

---

## 6. Security, Trust Policy & SOPS Secret Boundary

### 6.1 Policy Configuration (`internal/krmfn/wasm/policy.go`)

```go
type SecretPolicy string

const (
    // SecretPolicyDeny refuses to pass decrypted SOPS secrets to external WASM functions.
    SecretPolicyDeny SecretPolicy = "deny"
    // SecretPolicyRedact strips kind: Secret items before calling WASM and restores them after.
    SecretPolicyRedact SecretPolicy = "redact"
    // SecretPolicyAllow passes all items (including decrypted Secrets) to trusted WASM functions.
    SecretPolicyAllow SecretPolicy = "allow"
)

type Policy struct {
    Enabled           bool
    AllowedRegistries []string      // e.g. ["ghcr.io/acme/kiln-fn/*"]
    RequireDigest     bool          // require @sha256:... pinning
    Timeout           time.Duration // default: 5s
    MaxMemoryPages    uint32        // 64 KiB/page; default: 1024 (64 MiB)
    MaxWasmBytes      int64         // default: 16 MiB
    MaxOutputBytes    int64         // default: 16 MiB
    MaxStderrBytes    int64         // default: 256 KiB
    MaxCachedModules  int           // default: 32
    SecretPolicy      SecretPolicy  // default: SecretPolicyRedact
}
```

### 6.2 Secure Defaults: `kilnd` vs `kiln` CLI

| Setting | `kilnd` Controller Default | `kiln` CLI Default |
|---|---|---|
| `--wasm-enable` | **`false`** (explicit opt-in) | **`false`** (or enabled when `--wasm-map` / `--wasm-enable` passed) |
| `--wasm-require-digest` | **`true`** (immutable supply chain) | **`false`** (convenient dev iteration) |
| `--wasm-allowed-registries` | **empty** (must be explicitly configured when `--wasm-enable=true`) | `*` (when `--wasm-enable=true`) |
| `--wasm-timeout` | `5s` | `15s` |
| `--wasm-max-memory-mb` | `64` | `128` |
| `--wasm-secret-policy` | `redact` | `redact` |

### 6.3 SOPS Secret Boundary Protection
In [`Runner.runPackageTree`](../../internal/pipeline/runner.go#L167-L174), SOPS-encrypted `local-config` inputs are decrypted in memory before mutators run. To prevent accidental exfiltration or leakage of secret material into stdout/results of third-party WASM functions:
- Under `SecretPolicyRedact` (default): before invoking a WASM processor, temporarily partition out any `kind: Secret` (or SOPS-decrypted `local-config`) nodes, run the WASM function on the remaining resources, and re-merge the untouched secret nodes afterward (preserving their original order).
- Under `SecretPolicyDeny`: fail closed with an explicit error if decrypted secrets exist in the package and a WASM function is invoked.
- Under `SecretPolicyAllow`: explicitly opted in for trusted org-internal WASM functions that intentionally transform Secrets.

---

## 7. Caching, Concurrency & Memory Management

1. **Single `wazero.Runtime` per `wasm.Runner`:**
   - Configured with `wazero.NewRuntimeConfig().WithCloseOnContextDone(true).WithMemoryLimitPages(policy.MaxMemoryPages)`.
   - Backed by `wazero.NewCompilationCacheWithDir(filepath.Join(cacheDir, "wasm-compiled"))` when `cacheDir != ""`, so `kilnd` pod restarts skip recompilation.
   - `wasi_snapshot_preview1.MustInstantiate(ctx, rt)` registered once on startup.
2. **L1 In-Memory `CompiledModule` LRU Cache:**
   - Keyed by immutable layer digest (`sha256:<hex>`).
   - Bounded to `MaxCachedModules` (default 32).
   - Protected by reference counting (or close-on-eviction after in-flight invocations finish) so an evicted module is never closed while another goroutine is instantiating it.
3. **Singleflight Pull & Compile:**
   - If 4 `PackageDeployment`s reconcile concurrently and reference the same uncached WASM digest, only **one** goroutine pulls and compiles the module while the other 3 await the same result.
4. **Graceful Shutdown:**
   - `wasm.Runner.Close(ctx)` closes the `wazero.Runtime` and compilation cache when `kilnd` shuts down (wired into `ctrl.Manager` or `defer` in [`cmd/kilnd/main.go`](../../cmd/kilnd/main.go)).

---

## 8. CLI & Controller UX + Observability

### 8.1 `kiln fn` Subcommands (`internal/cli/fn.go`)

| Command | Description |
|---|---|
| `kiln fn init <dir> [--name ...] [--lang go\|tinygo\|rust]` | Scaffolds a ready-to-build WASI KRM function project (`main.go`, `go.mod`, `main_test.go`, `Makefile`). |
| `kiln fn build [dir] [-o dist/fn.wasm]` | Compiles the function with `GOOS=wasip1 GOARCH=wasm go build -trimpath -ldflags="-s -w"`. |
| `kiln fn push <wasm-file> <oci-ref> [--gzip]` | Pushes the `.wasm` binary as an OCI WASM artifact (`application/vnd.kiln.fn.wasm.v1`) and prints the pinned `image@sha256:...` reference ready for `Kptfile`. |
| `kiln fn pack <feature-def.yaml> -o <fn.wasm> [--push <oci-ref>]` | *(Phase 5)* Embeds a `FeatureDefinition` + Kiln's `apply-feature` engine into a standalone WASI KRM function so teams can ship reusable catalog features without copying `FeatureDefinition` YAML into every package. |

### 8.2 Execution Flags on `kiln render|validate|diff|apply`
- `--wasm-enable` — Allow resolving unknown `Kptfile` images as WASM functions.
- `--wasm-map <image>=<path.wasm>` (repeatable) — Map a `Kptfile` image URI directly to a local `.wasm` file for fast inner-loop development without pushing to an OCI registry (automatically enables WASM for mapped images).
- `--wasm-allowed-registries` — Comma-separated glob patterns.
- `--wasm-require-digest` — Require `@sha256:...` digests on remote WASM images.
- `--wasm-timeout` / `--wasm-max-memory-mb` / `--wasm-secret-policy`.

### 8.3 `kilnd` Flags (`cmd/kilnd/main.go`)
- `--wasm-enable` (default `false`)
- `--wasm-allowed-registries` (comma-separated globs, required when `--wasm-enable=true`)
- `--wasm-require-digest` (default `true`)
- `--wasm-pull-secret` (`namespace/name` of a `kubernetes.io/dockerconfigjson` Secret)
- `--wasm-timeout` (default `5s`)
- `--wasm-max-memory-mb` (default `64`)
- `--wasm-max-cached-modules` (default `32`)
- `--wasm-secret-policy` (default `redact`)

### 8.4 Prometheus Metrics & Structured Logging
Registered alongside existing controller metrics:
- `kiln_wasm_executions_total{image, outcome}` (`outcome`: `success` | `validation_error` | `timeout` | `oom` | `policy_denied` | `error`)
- `kiln_wasm_execution_duration_seconds{image}` (histogram)
- `kiln_wasm_cache_requests_total{tier, result}` (`tier`: `memory` | `disk`, `result`: `hit` | `miss`)
- Structured `slog` audit logs on every cold pull/compile (`image`, `digest`, `size_bytes`, `compile_ms`) and every policy denial (`image`, `reason`).

---

## 9. Phased Implementation Plan

### Milestone 1 — Context-Aware Pipeline & Resolver Abstraction
**Goal:** Prepare `registry` and `pipeline.Runner` for pluggable, context-aware processors without changing any existing behavior.

- **Files:**
  - `internal/krmfn/registry/registry.go` — Add `ContextProcessor`, `ContextProcessorFunc`, `AdaptProcessor`, `Resolver`, and `Registry.ResolveContext` / `ChainResolver`.
  - `internal/pipeline/runner.go` — Add `WithResolver`, propagate `ctx` into `executeFunction`, call `ProcessContext`.
  - `internal/pipeline/runner_test.go` — Add unit tests verifying `ctx` cancellation halts pipeline execution cleanly and fallback resolvers are consulted only on built-in misses.
- **Acceptance criteria:** `make check` passes; zero behavior change for existing packages.

### Milestone 2 — Core `wazero` Sandbox Runtime & Local Execution (`internal/krmfn/wasm`)
**Goal:** Execute real `wasm32-wasip1` KRM functions in-process with full sandboxing, caching, and resource limits.

- **Files:**
  - `go.mod` / `go.sum` — Add `github.com/tetratelabs/wazero`.
  - `internal/krmfn/wasm/policy.go` — `Policy`, validation, registry glob matching, `SecretPolicy`.
  - `internal/krmfn/wasm/runtime.go` & `cache.go` — Shared `wazero.Runtime`, L1 ref-counted LRU cache, L2 disk compilation cache, singleflight deduplication.
  - `internal/krmfn/wasm/processor.go` — `ResourceList` YAML ↔ WASI stdio marshaling (preserving YAML comments & path annotations), bounded writers, timeout & exit-code handling.
  - `internal/krmfn/wasm/testdata/` — Minimal Go `wasip1` test fixtures compiled via `go test` (`mutator`, `validator`, `infinite_loop`, `memory_bomb`, `stdout_bomb`, `fs_read_attempt`).
  - `internal/krmfn/wasm/wasm_test.go` — Security & functional test suite + instantiation benchmark (`go test -bench`).
- **Acceptance criteria:**
  - Mutator & validator `.wasm` functions execute and preserve `# kpt-set:` YAML comments.
  - Infinite loop aborts within timeout; memory bomb hits `MaxMemoryPages`; stdout bomb hits `MaxOutputBytes`; filesystem/env/network attempts fail cleanly.
  - Parallel invocations (`t.Parallel()` / `-race`) pass with zero data races.
  - `go test -count=1 ./cmd/kilnd` (`deps_test.go`) passes.

### Milestone 3 — OCI WASM Artifact Push/Pull & Resolver Integration
**Goal:** Publish and pull `.wasm` functions via OCI registries using Kiln's existing `oras.land/oras-go/v2` client.

- **Files:**
  - `internal/source/oci/wasm.go` & `wasm_test.go` — `PushWasm`, `PullWasm`, media types, digest verification, `\x00asm` magic check, optional gzip decompression with size cap.
  - `internal/krmfn/wasm/loader.go` & `resolver.go` — Combine `--wasm-map` local overrides + OCI puller + on-disk blob cache + `Policy` gate into a `registry.Resolver`.
  - `internal/pipeline/runner.go` — Enforce `SecretPolicy` (`redact`/`deny`/`allow`) when invoking non-built-in WASM processors on packages containing decrypted SOPS inputs.
- **Acceptance criteria:**
  - End-to-end test pushing a `.wasm` function to an in-process OCI registry test server (`httptest`), referencing it by `@sha256:...` in a `Kptfile`, and rendering via `pipeline.Runner`.
  - Digest tampering fails closed with `oci.ErrDigestMismatch`.
  - `SecretPolicyRedact` guarantees decrypted `Secret` data is never present in WASM `stdin`.

### Milestone 4 — CLI (`kiln`) & Controller (`kilnd`) Wiring + Observability
**Goal:** Expose ergonomic CLI commands/flags and production-safe controller wiring.

- **Files:**
  - `internal/cli/wasm_flags.go` — Shared `--wasm-*` flag group wired into `render`, `validate`, `diff`, `apply`.
  - `internal/cli/fn.go` & `fn_test.go` — `kiln fn init`, `kiln fn build`, `kiln fn push`.
  - `cmd/kilnd/main.go` — Wire `--wasm-*` flags, `--wasm-pull-secret` (via `mgr.GetAPIReader()`), shared `wasm.Runner` passed into `pipeline.New(pipeline.WithResolver(...))`, and graceful `Close()`.
  - `internal/krmfn/wasm/metrics.go` — Prometheus metrics registered on controller-runtime metrics registry.
  - `docs/krm-functions-reference.md` & `README.md` — Document custom WASM functions, flags, and authoring guide.
- **Acceptance criteria:**
  - `kiln fn init` → `kiln fn build` → `kiln render --wasm-map ...` works end-to-end.
  - `kilnd` starts with `--wasm-enable=false` by default (zero WASM overhead), rejects non-allowlisted or unpinned WASM images when enabled, and emits Prometheus metrics.

### Milestone 5 — `kiln fn pack` (Packaging `FeatureDefinition`s as OCI/WASM Functions)
**Goal:** Let platform teams package declarative `FeatureDefinition` YAML files into self-contained, versioned OCI/WASM catalog functions.

- **Design:**
  - Provide a thin WASI entrypoint wrapper (`cmd/kiln-fn/packed-feature/`) that embeds a `FeatureDefinition` YAML byte slice (via `go:embed` or a generated Go temp workspace built with `GOOS=wasip1 GOARCH=wasm`) and delegates directly to [`internal/krmfn/applyfeature`](../../internal/krmfn/applyfeature/processor.go) with `spec.definitionRef` pre-bound.
  - `kiln fn pack functions/feature-ingress.yaml -o dist/ingress.wasm [--push ghcr.io/acme/kiln-fn/ingress:v1.0.0]` validates the `FeatureDefinition` schema, compiles the self-contained `.wasm`, and optionally pushes it to OCI.
  - Consumers then only need `config/ingress.yaml` (`ApplyFeature` without copying `FeatureDefinition` YAML) + the pinned `Kptfile` mutator image.

---

## 10. Verification & Test Matrix

| Category | Test Case | Expected Behavior |
|---|---|---|
| **Functional** | Go `wasip1` mutator adds label/sidecar | Mutated YAML returned; `# kpt-set:` comments & `config.kubernetes.io/path` preserved |
| **Functional** | Go `wasip1` validator emits `Severity: error` `Result` & exits `1` | `pipeline.Runner` collects structured `ValidationError` and fails closed |
| **Security** | Infinite loop (`for {}`) WASM module | Aborted at `Policy.Timeout` via `WithCloseOnContextDone(true)` |
| **Security** | Memory bomb allocating > `MaxMemoryPages` | Trapped cleanly by `wazero`; host process memory unaffected |
| **Security** | Stdout bomb writing > `MaxOutputBytes` | Aborted cleanly with `ErrOutputLimitExceeded` |
| **Security** | Module attempts `os.ReadFile("/etc/passwd")`, `os.Environ()`, or TCP dial | Fails inside sandbox (`ENOSYS` / `ENOENT`, empty env) |
| **Security** | Unlisted registry or missing `@sha256:` when `RequireDigest=true` | Rejected before any network request is made |
| **Security** | Package with SOPS-decrypted `Secret` + `SecretPolicyRedact` | WASM module never sees `Secret` in `stdin`; `Secret` preserved in final output |
| **Supply Chain** | OCI blob bytes do not match manifest digest | Rejected with `oci.ErrDigestMismatch` before compilation |
| **Concurrency** | 16 goroutines running same digest concurrently (`go test -race`) | Single OCI pull + compile via singleflight; zero race warnings |
| **Binary Hygiene** | `go test -count=1 ./cmd/kilnd` | `TestControllerNeverLinksForbiddenHeavyDependencies` remains green |
