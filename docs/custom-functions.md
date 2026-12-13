# Writing & Running Custom KRM Functions (WASI / `wazero`)

Kiln lets you extend `Kptfile` pipelines with your own custom mutators and validators compiled to **WebAssembly (`wasm32-wasip1`)**. Both `kiln` and `kilnd` execute them **in-process** via pure-Go [`wazero`](https://wazero.io/) — zero Docker/containerd sidecars, zero CGO, and sub-5 ms steady-state invocation after compilation caching.

---

## Table of Contents

1. [When to Write a Custom Function](#1-when-to-write-a-custom-function)
2. [How Custom Functions Work](#2-how-custom-functions-work)
3. [Quick Start: `init` → `build` → Local Test → `push`](#3-quick-start-init--build--local-test--push)
4. [Authoring Guide](#4-authoring-guide)
   - [4.1 Mutator Example (Go `wasip1`)](#41-mutator-example-go-wasip1)
   - [4.2 Validator Example (Structured `Results`)](#42-validator-example-structured-results)
   - [4.3 Other Languages (TinyGo, Rust, Zig)](#43-other-languages-tinygo-rust-zig)
5. [Wiring into `Kptfile` & Selectors](#5-wiring-into-kptfile--selectors)
6. [Running Locally (`kiln` CLI Flags)](#6-running-locally-kiln-cli-flags)
7. [Running in `kilnd` (GitOps Controller)](#7-running-in-kilnd-gitops-controller)
8. [Security Model, Trust Policy & SOPS Secret Boundary](#8-security-model-trust-policy--sops-secret-boundary)
9. [OCI Artifact Format & Caching](#9-oci-artifact-format--caching)
10. [Prometheus Metrics & Troubleshooting](#10-prometheus-metrics--troubleshooting)

---

## 1. When to Write a Custom Function

Choose the lightest mechanism that fits your use case:

| Need | Recommended Mechanism |
|---|---|
| Toggle resources, validate params with OpenAPI/CEL, or apply targeted `set`/`merge`/`listAppend`/`remove` mutations | Declarative [`FeatureDefinition` + `ApplyFeature`](krm-functions-reference.md#apply-feature) (no code needed) |
| Propagate scalars, wire cross-resource refs, set labels/annotations/namespace | Built-in Kpt catalog functions (`apply-setters`, `apply-replacements`, `search-replace`, `set-labels`, `set-namespace`) |
| Custom org-wide mutation logic, dynamic resource synthesis, or cross-resource policy validation in Go / Rust / TinyGo | **Custom WASI KRM function (`kiln fn`)** |

---

## 2. How Custom Functions Work

```mermaid
flowchart LR
    Kptfile["Kptfile mutator/validator"] --> Builtin{"Built-in Go Registry"}
    Builtin -- "hit" --> Go["In-process Go Processor"]
    Builtin -- "miss" --> Policy{"WASM Policy Gate\n(enabled, allowlist, @sha256)"}
    Policy -- "allowed" --> Load["--wasm-map or OCI Pull\n+ L1/L2 Compiled Cache"]
    Load --> Sandbox["wazero WASI Sandbox\nstdin: ResourceList YAML\nstdout: ResourceList YAML"]
    Sandbox --> Out["Updated Resources + Results"]
```

- **Standard KRM Functions Spec:** Your WASM binary reads a `config.kubernetes.io/v1` `ResourceList` YAML document from `stdin` (`items` + optional `functionConfig`) and writes the resulting `ResourceList` YAML (`items` + optional `results`) to `stdout`.
- **Comment & path preservation:** Kiln serializes and parses `ResourceList` via `kyaml` `RNode`, preserving `# kpt-set:` comments and `config.kubernetes.io/path` / `config.kubernetes.io/index` annotations.
- **Built-in priority:** Compiled-in Kiln and Kpt catalog functions always resolve in-process first; unknown images fall through to the WASM resolver.

---

## 3. Quick Start: `init` → `build` → Local Test → `push`

### 1. Scaffold a Go `wasip1` function

```bash
kiln fn init ./functions/enforce-team-label --module github.com/my-org/kiln-fn/enforce-team-label
cd ./functions/enforce-team-label
go mod tidy
```

### 2. Compile to `wasm32-wasip1`

```bash
kiln fn build . -o dist/enforce-team-label.wasm
```

Under the hood, `kiln fn build` runs:
```bash
GOOS=wasip1 GOARCH=wasm go build -trimpath -ldflags="-s -w" -o dist/enforce-team-label.wasm .
```

### 3. Test locally against a Kpt package (`--wasm-map`)

Reference the function in your package's `Kptfile`:

```yaml
apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: my-app
pipeline:
  mutators:
    - name: enforce-team-label
      image: ghcr.io/my-org/kiln-fn/enforce-team-label:v0.1.0
      configMap:
        labelKey: org.my-org/team
        labelValue: platform
```

Run `kiln render`, `kiln validate`, `kiln diff`, or `kiln apply` with `--wasm-map` to iterate locally without pushing to a registry:

```bash
kiln render ./packages/my-app \
  --wasm-map ghcr.io/my-org/kiln-fn/enforce-team-label:v0.1.0=./functions/enforce-team-label/dist/enforce-team-label.wasm
```

### 4. Push to an OCI registry and pin by digest

```bash
export GHCR_TOKEN=...
kiln fn push ./functions/enforce-team-label/dist/enforce-team-label.wasm \
  ghcr.io/my-org/kiln-fn/enforce-team-label:v0.1.0 \
  --token-env GHCR_TOKEN
```

`kiln fn push` prints the immutable digest-pinned reference:
```text
Pushed WASM KRM function ghcr.io/my-org/kiln-fn/enforce-team-label:v0.1.0
  Digest: sha256:...
  Pinned: ghcr.io/my-org/kiln-fn/enforce-team-label@sha256:...
  Size:   ... bytes
```

Paste the pinned `@sha256:...` URI into `Kptfile` for reproducible, supply-chain-safe GitOps reconciliation.

---

## 4. Authoring Guide

### 4.1 Mutator Example (Go `wasip1`)

Use `sigs.k8s.io/kustomize/kyaml/fn/framework` (the same SDK Kiln uses internally):

```go
package main

import (
	"fmt"
	"os"

	"sigs.k8s.io/kustomize/kyaml/fn/framework"
	"sigs.k8s.io/kustomize/kyaml/fn/framework/command"
	"sigs.k8s.io/kustomize/kyaml/kio"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

type config struct {
	Data map[string]string `yaml:"data"`
}

func main() {
	var cfg config
	p := framework.SimpleProcessor{
		Config: &cfg,
		Filter: kio.FilterFunc(func(items []*yaml.RNode) ([]*yaml.RNode, error) {
			team := cfg.Data["team"]
			if team == "" {
				return nil, fmt.Errorf("configMap.data.team is required")
			}
			for _, item := range items {
				if item.GetAnnotations()["config.kubernetes.io/local-config"] == "true" {
					continue
				}
				if err := item.PipeE(yaml.SetLabel("org.example/team", team)); err != nil {
					return nil, err
				}
			}
			return items, nil
		}),
	}
	if err := command.Build(p, command.StandaloneDisabled, false).Execute(); err != nil {
		os.Exit(1)
	}
}
```

### 4.2 Validator Example (Structured `Results`)

Validators emit structured `framework.Results` on the output `ResourceList`. When a validator writes error-severity `results` and exits non-zero (or zero), `kiln validate` and `kilnd` collect them into a structured `ValidationError`:

```go
package main

import (
	"os"

	"sigs.k8s.io/kustomize/kyaml/fn/framework"
	"sigs.k8s.io/kustomize/kyaml/fn/framework/command"
)

func main() {
	p := framework.ResourceListProcessorFunc(func(rl *framework.ResourceList) error {
		for _, item := range rl.Items {
			if item.GetKind() != "Deployment" {
				continue
			}
			if item.GetLabels()["org.example/team"] == "" {
				rl.Results = append(rl.Results, &framework.Result{
					Message:  "Deployment must set label org.example/team",
					Severity: framework.Error,
					ResourceRef: &yaml.ResourceIdentifier{
						TypeMeta: yaml.TypeMeta{APIVersion: item.GetApiVersion(), Kind: item.GetKind()},
						NameMeta: yaml.NameMeta{Name: item.GetName(), Namespace: item.GetNamespace()},
					},
				})
			}
		}
		if rl.Results.ErrorOrDie() != nil {
			return rl.Results
		}
		return nil
	})
	if err := command.Build(p, command.StandaloneDisabled, false).Execute(); err != nil {
		os.Exit(1)
	}
}
```

### 4.3 Other Languages (TinyGo, Rust, Zig)

Any language that targets `wasm32-wasip1` works identically — no Kiln-specific SDK is required:
- **Rust:** `cargo build --target wasm32-wasip1 --release` (read `stdin`, parse/modify YAML with `serde_yaml`, write `ResourceList` YAML to `stdout`).
- **TinyGo:** `tinygo build -target=wasip1 -o fn.wasm .` (produces much smaller `.wasm` binaries, typically < 1 MiB).
- **Important:** Do not rely on host filesystem, environment variables, or outbound network sockets — the WASI sandbox intentionally blocks all three.

---

## 5. Wiring into `Kptfile` & Selectors

Custom WASM functions support the full Kpt v1 `Function` specification, including `configPath`, inline `configMap`, `selectors`, and `exclude`:

```yaml
apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: my-app
pipeline:
  mutators:
    - name: enforce-team-label
      image: ghcr.io/my-org/kiln-fn/enforce-team-label@sha256:0123456789abcdef...
      configMap:
        team: platform
      selectors:
        - kind: Deployment
        - kind: StatefulSet
  validators:
    - name: require-probes
      image: ghcr.io/my-org/kiln-fn/require-probes@sha256:fedcba9876543210...
```

---

## 6. Running Locally (`kiln` CLI Flags)

`kiln render`, `kiln validate`, `kiln diff`, and `kiln apply` all share the `--wasm-*` flag group:

| Flag | Default | Description |
|---|---|---|
| `--wasm-enable` | `false` | Allow pulling and executing remote WASM OCI artifacts referenced in `Kptfile` |
| `--wasm-map <img=path>` | *(none)* | Map a `Kptfile` image URI (or base repo) to a local `.wasm` file (repeatable; works without `--wasm-enable`) |
| `--wasm-allowed-registries` | `*` | Comma-separated glob patterns of allowed remote registries |
| `--wasm-require-digest` | `false` | Require `@sha256:<64-hex>` pinning on remote WASM images |
| `--wasm-timeout` | `15s` | Per-invocation execution deadline |
| `--wasm-max-memory-mb` | `128` | Maximum WASM linear memory per instance (in MiB) |
| `--wasm-secret-policy` | `redact` | How `kind: Secret` items are handled: `redact` \| `deny` \| `allow` |
| `--wasm-insecure` | `false` | Allow plain HTTP when pulling from local dev OCI registries |

Example with a remote OCI WASM function:

```bash
kiln render ./packages/my-app \
  --wasm-enable \
  --wasm-allowed-registries "ghcr.io/my-org/kiln-fn/*" \
  --wasm-require-digest
```

### Local OCI Registry Authentication & `~/.kiln/config.yaml`

For private or self-hosted OCI registries, `kiln render|validate|diff|apply`, `kiln fn push`, and `kiln pkg push|pull` resolve local OCI credentials automatically in this order:

1. Explicit CLI flags (`--username` + `--password-env` / `--token-env` on `kiln fn push`)
2. `KILN_OCI_TOKEN` environment variable
3. Docker credential helpers (`credHelpers` / `credsStore` via `docker-credential-<helper> get`) and `auths` in `~/.docker/config.json` (or `KILN_DOCKER_CONFIG` / `oci.dockerConfig` in `~/.kiln/config.yaml`)

You can also store default local WASM and OCI paths in `~/.kiln/config.yaml`:

```yaml
oci:
  dockerConfig: ~/.docker/config.json
wasm:
  enabled: true
  allowedRegistries:
    - ghcr.io/my-org/kiln-fn/*
    - zot.homelab.lan/kiln-fn/*
  requireDigest: false
  secretPolicy: redact
```

---

## 7. Running in `kilnd` (GitOps Controller)

In `kilnd`, WASM execution is **disabled by default** (`--wasm-enable=false`) with zero runtime memory overhead. Enable the sandbox on `kilnd` and authorize registries declaratively using **`FunctionSource`** resources in `kiln-system` (no controller restarts when adding registries or rotating credentials):

### 7.1 Enable WASM in `kilnd`

```yaml
args:
  - --wasm-enable=true
  - --wasm-function-namespace=kiln-system
  - --wasm-timeout=5s
  - --wasm-max-memory-mb=64
  - --wasm-max-cached-modules=32
  - --wasm-secret-policy=redact
```

| Flag | Default | Description |
|---|---|---|
| `--wasm-enable` | `false` | Master kill-switch opting into sandboxed WASM execution |
| `--wasm-function-namespace` | `--global-secret-namespace`, `POD_NAMESPACE`, or `kiln-system` | Admin-controlled namespace searched for global `FunctionSource` CRs |
| `--wasm-allow-user-function-sources` | `false` | Opt in to allowing `PackageDeployment`s to also match `FunctionSource` CRs in their own namespace |
| `--wasm-timeout` | `5s` | Hard CPU/wall-clock deadline per invocation |
| `--wasm-max-memory-mb` | `64` | Hard WASM linear memory cap per instance |
| `--wasm-max-cached-modules` | `32` | Bounded L1 LRU cache of compiled modules |
| `--wasm-secret-policy` | `redact` | Default `redact` \| `deny` \| `allow` (can be overridden per `FunctionSource`) |

### 7.2 Authorize Private / Self-Hosted Registries with `FunctionSource`

Create the registry pull Secret in `kiln-system` with `kiln secret create oci`:

```bash
kiln secret create oci zot-creds \
  --namespace kiln-system \
  --server zot.homelab.lan \
  --username kilnd \
  --password-env ZOT_TOKEN
```

Then declare a `FunctionSource` in `kiln-system` (e.g. inside your root `clusters/homelab/` App-of-Apps package):

```yaml
apiVersion: kiln.dev/v1alpha1
kind: FunctionSource
metadata:
  name: homelab-zot
  namespace: kiln-system
spec:
  registry: zot.homelab.lan/kiln-fn/*
  requireDigest: true          # Default: true (enforces @sha256:... pinning)
  insecure: false              # Set true only for plain-HTTP homelab registries
  secretPolicy: redact         # redact | deny | allow
  secretRef:
    name: zot-creds            # Read cachelessly via APIReader (never cached in informer RAM)
```

`FunctionSource` supports both `kubernetes.io/dockerconfigjson` Secrets and Opaque Secrets with `username`/`password` or `token` keys. Raw Secret bytes are zeroed immediately after constructing the OCI client, and pulled `.wasm` blobs are cached by immutable digest so warm reconciles do not re-read the Secret.

**Multi-namespace isolation:**
- When `--wasm-allow-user-function-sources=false` *(default)*, only `FunctionSource` objects in `kiln-system` are evaluated.
- When `--wasm-allow-user-function-sources=true`, a `PackageDeployment` in namespace `team-a` checks `FunctionSource` objects in `team-a` first, then falls back to `kiln-system` (it can never match `FunctionSource`s in `team-b`).
- A `FunctionSource` in `team-a` may reference a `secretRef` in `team-a` or a shared global Secret in `kiln-system` (`secretRef.namespace: kiln-system`), and is strictly denied from referencing Secrets in any other user namespace.

---

## 8. Security Model, Trust Policy & SOPS Secret Boundary

Every WASM invocation runs inside a strict `wazero` sandbox:
- **Zero host capabilities:** No filesystem preopens, no host environment variables, no outbound network sockets.
- **Hard resource caps:** Enforced via `WithCloseOnContextDone(true)` (`--wasm-timeout`), `WithMemoryLimitPages` (`--wasm-max-memory-mb`), and bounded `stdout` (16 MiB) / `stderr` (256 KiB) writers.
- **Supply-chain checks:** Remote blobs are SHA-256 verified against the OCI layer descriptor and checked for the `\x00asm` binary magic header before compilation.
- **SOPS / `Secret` boundary (`--wasm-secret-policy`):**
  - `redact` *(default)*: Strips all `kind: Secret` objects before invoking the WASM function and restores them at their original positions afterward — external WASM functions never see plaintext secrets.
  - `deny`: Fails closed with `ErrSecretPolicyDenied` if any `Secret` is present when invoking a WASM function.
  - `allow`: Explicitly opts in to passing `Secret` resources to trusted org-internal WASM functions.

---

## 9. OCI Artifact Format & Caching

`kiln fn push` and `kiln` / `kilnd` pulls use OCI 1.1 artifacts:

| Field | Value |
|---|---|
| `artifactType` | `application/vnd.kiln.fn.wasm.v1` |
| Layer `mediaType` | `application/vnd.wasm.content.layer.v1+wasm` (or `+wasm+gzip` when `--gzip=true`, the default) |
| Manifest annotations | `dev.kiln.fn.name`, `dev.kiln.fn.abi: "wasi-p1-krm-v1"`, `org.opencontainers.image.revision` |

**Two-tier caching (`kilnd`):**
- **L1 (RAM):** Reference-counted LRU cache of `wazero.CompiledModule` keyed by immutable `sha256` digest with singleflight compilation deduplication.
- **L2 (Disk):** Raw blobs in `<cache-dir>/wasm-blobs/<sha256>` and `wazero` compilation cache in `<cache-dir>/wasm-compiled/` so pod restarts skip recompilation.

---

## 10. Prometheus Metrics & Troubleshooting

When `--wasm-enable=true` in `kilnd`, the following metrics are exposed on `:8080/metrics`:
- `kiln_wasm_executions_total{image, outcome}` (`success`, `validation_error`, `timeout`, `oom`, `policy_denied`, `error`)
- `kiln_wasm_execution_duration_seconds{image}`
- `kiln_wasm_cache_requests_total{tier, result}` (`tier`: `memory` \| `disk`, `result`: `hit` \| `miss`)

**Common errors:**
- `wasm: function denied by policy: WASM functions are disabled` → Pass `--wasm-enable` (or `--wasm-map` locally).
- `wasm: function denied by policy: image ... must be pinned by @sha256:<digest>` → Pin the image using the `Pinned:` reference printed by `kiln fn push` (or set `--wasm-require-digest=false` in dev).
- `wasm: execution timed out` → Increase `--wasm-timeout` or check for infinite loops in the function.
- `wasm: secret policy denies passing Secret resources` → Use `--wasm-secret-policy=redact` (default) or `allow` for trusted functions.
