# Getting Started with Kiln

Kiln is a lightweight, Kpt-native Kubernetes deployment engine consisting of two binaries that share the exact same Go execution engine:

- **`kiln`** — CLI for importing Helm charts, configuring package features, validating, rendering, diffing, applying/pruning packages, pushing/pulling OCI artifacts, and bootstrapping clusters.
- **`kilnd`** — Ultra-lightweight, cacheless GitOps controller (~25–50 MiB RAM, distroless container, zero `git` binary or Helm SDK) that continuously reconciles Kpt packages from Git repositories and OCI registries.

This guide walks you step by step through installing Kiln, authoring or importing a Kpt package, managing SOPS secrets safely, deploying directly from your laptop or CI, publishing packages to OCI registries, and running continuous GitOps with `kilnd`.

---

## Table of Contents

1. [Prerequisites & Installation](#1-prerequisites--installation)
   - [Local CLI Configuration (`~/.kiln/config.yaml`)](#local-cli-configuration-kilnconfigyaml)
   - [Kubeconfig & Switching Contexts](#kubeconfig--switching-contexts)
2. [How Kiln Works (2-Minute Mental Model)](#2-how-kiln-works-2-minute-mental-model)
3. [Create or Import Your First Package](#3-create-or-import-your-first-package)
   - [Option A: Import a Helm Chart](#option-a-import-a-helm-chart)
   - [Option B: Create a Minimal Package from Scratch](#option-b-create-a-minimal-package-from-scratch)
4. [Configure Features, Validate & Render Locally](#4-configure-features-validate--render-locally)
5. [Manage Secrets Safely with SOPS + `age`](#5-manage-secrets-safely-with-sops--age)
6. [Deploy Directly or from CI (`diff`, `apply`, `destroy`)](#6-deploy-directly-or-from-ci-diff-apply-destroy)
7. [Publish & Pull Immutable Packages via OCI (`kiln pkg`)](#7-publish--pull-immutable-packages-via-oci-kiln-pkg)
8. [Continuous GitOps with `kilnd`](#8-continuous-gitops-with-kilnd)
   - [Build the Distroless Controller Image](#81-build-the-distroless-controller-image)
   - [Bootstrap a Cluster (`kiln bootstrap`)](#82-bootstrap-a-cluster-kiln-bootstrap)
   - [Configure `PackageSource` (OCI & Git)](#83-configure-packagesource-oci--git)
   - [Configure `PackageDeployment`](#84-configure-packagedeployment)
   - [Embedded Web UI (`:8082`)](#85-embedded-web-ui-8082)
   - [Observe Status, Events & Metrics](#86-observe-status-events--metrics)
9. [Running Unit & Real-K3s Integration Tests](#9-running-unit--real-k3s-integration-tests)
10. [Annotations & Quick Command Reference](#10-annotations--quick-command-reference)

---

## 1. Prerequisites & Installation

### Requirements

- **Go** (matches `go.mod` toolchain) to build from source
- **Kubernetes cluster + `kubectl`** (any local cluster like `k3d`, `kind`, `k3s`, OrbStack/Docker Desktop Kubernetes, or a remote cluster) for `diff`, `apply`, `destroy`, and `bootstrap`
- **Optional:** [`age`](https://github.com/FiloSottile/age) and [`sops`](https://github.com/getsops/sops) for encrypting Kubernetes `Secret` manifests
- **Optional:** Docker for building the `kilnd` distroless image and running `make test-integration`

### Install `kiln` (Linux & macOS)

Install the latest prebuilt binary (`amd64` / `arm64`) with automatic SHA-256 verification against `checksums.txt`:

```sh
curl -fsSL https://raw.githubusercontent.com/magraef/kiln/main/scripts/install.sh | sh
```

You can pin a release tag or custom install directory with `-v` / `-b` (or `VERSION` / `INSTALL_DIR`):

```sh
curl -fsSL https://raw.githubusercontent.com/magraef/kiln/main/scripts/install.sh | sh -s -- -v v0.1.0 -b ~/.local/bin
```

### Build from Source

```bash
git clone https://github.com/magraef/kiln.git
cd kiln
make build
```

This builds the CLI, controller, and standalone KRM function binaries into `./bin/`:

- `./bin/kiln` — CLI (includes `kiln import helm`, `kustomize`, and `yaml`)
- `./bin/kilnd` — lightweight GitOps controller (strictly excludes Helm/Kustomize SDKs)
- `./bin/kiln-fn-{apply-feature,pod-checksum,validate-features}` — standalone KRM function binaries (and `FROM scratch` OCI images via `build/Dockerfile.fn`) for `kpt fn render` parity

Add `./bin` to your `PATH` (or copy the binaries to `/usr/local/bin`):

```bash
export PATH="$PWD/bin:$PATH"
kiln --help
```

### Local CLI Configuration (`~/.kiln/config.yaml`)

For local CLI usage, Kiln optionally reads `~/.kiln/config.yaml` (override the file path with `KILN_CONFIG`). Only non-secret file paths and defaults belong here — raw tokens and private keys are never stored in the config file:

```yaml
sops:
  ageKeyFile: ~/.config/sops/age/keys.txt
git:
  useLocalAuth: true              # Default: true (SSH agent / ~/.ssh keys for SSH; KILN_GIT_TOKEN / git credential fill for HTTPS)
  sshKeyFile: ~/.ssh/id_ed25519   # Optional explicit SSH key override (also via KILN_GIT_SSH_KEY_FILE)
  knownHostsFile: ~/.ssh/known_hosts
oci:
  dockerConfig: ~/.docker/config.json
wasm:
  enabled: false                  # Set true to allow remote WASM KRM functions without passing --wasm-enable
  allowedRegistries:
    - ghcr.io/my-org/kiln-fn/*
  requireDigest: false
  secretPolicy: redact
```

**Precedence (highest → lowest):**
1. **CLI flags** (`--sops-age-key-file`, `--wasm-*`)
2. **Environment variables** (`SOPS_AGE_KEY`, `SOPS_AGE_KEY_FILE`, `KILN_GIT_SSH_KEY_FILE`, `KILN_GIT_KNOWN_HOSTS_FILE`, `KILN_GIT_TOKEN`, `KILN_GIT_USE_LOCAL_AUTH`, `KILN_OCI_TOKEN`, `KILN_DOCKER_CONFIG`)
3. **`~/.kiln/config.yaml`**
4. **Ambient tool defaults** (`~/.config/sops/age/keys.txt`, `SSH_AUTH_SOCK`, `~/.ssh/id_ed25519` / `id_rsa`, `git credential fill`, `~/.docker/config.json`)

> [!NOTE]
> Local CLI credentials and `~/.kiln/config.yaml` apply strictly to the `kiln` CLI. The in-cluster `kilnd` controller never probes ambient SSH/Git/SOPS credentials and reads only explicitly referenced Kubernetes `Secret`s.

### Kubeconfig & Switching Contexts

Every cluster-facing `kiln` command loads its Kubernetes client using standard `client-go` kubeconfig rules (`NewClientFromKubeconfig`).

**Kubeconfig resolution order (highest → lowest):**

1. **`--kubeconfig <path>`** flag on the command
2. **`KUBECONFIG`** environment variable (supports `:`-separated paths, merged in order)
3. **`~/.kube/config`** (default)
4. **In-cluster service account** (automatic fallback when `kiln` runs inside a Kubernetes Pod)

**Ways to switch clusters or contexts:**

1. **Per-command flags (recommended for one-off or multi-cluster runs):** pass `--context` (and optionally `--kubeconfig`) to override `current-context` without modifying `~/.kube/config`:

   ```bash
   # Target a specific context from your default kubeconfig
   kiln diff ./packages/workloads/traefik --context homelab
   kiln apply ./packages/workloads/traefik --context homelab --prune --wait

   # Target a separate kubeconfig file and context
   kiln bootstrap --kubeconfig ~/.kube/prod.yaml --context prod-eu
   kiln rollout history payments-api -n prod --kubeconfig ~/.kube/prod.yaml --context prod-eu
   ```

2. **Standard `kubectl` context switching:** when `--context` is omitted, `kiln` uses the `current-context` in your active kubeconfig, so `kubectl config use-context <name>` (or `kubectx <name>`) switches the target cluster for `kiln` too:

   ```bash
   kubectl config get-contexts
   kubectl config use-context staging
   kiln diff ./packages/workloads/traefik
   ```

3. **Per-shell or CI isolation via `KUBECONFIG`:** set `KUBECONFIG` in your shell or CI job to keep cluster selection scoped to that process:

   ```bash
   export KUBECONFIG="$HOME/.kube/homelab.yaml"
   kiln apply ./packages/workloads/traefik --prune --wait
   ```

**Commands accepting `--kubeconfig` and `--context`:**

| Command | Connects to Cluster? | Supports `--kubeconfig` & `--context` |
| --- | --- | --- |
| `kiln diff`, `kiln apply`, `kiln destroy` | Yes | Yes |
| `kiln bootstrap` | Yes | Yes |
| `kiln secret create git-ssh\|git-token\|oci\|sops-age` | Yes (unless `--export`) | Yes |
| `kiln rollout history\|undo\|resume` | Yes | Yes |
| `kiln import`, `kiln feature`, `kiln validate`, `kiln render`, `kiln pkg`, `kiln fn` | No (offline / registry only) | N/A |

> [!NOTE]
> `~/.kiln/config.yaml` intentionally does not store kubeconfig or context settings so `kiln` always stays in sync with `kubectl` and `KUBECONFIG`. For the `kilnd` controller, in-cluster runs use the Pod's `ServiceAccount` automatically; local development runs also honor `KUBECONFIG` / `~/.kube/config` via `controller-runtime`.

---

## 2. How Kiln Works (2-Minute Mental Model)

Every Kiln package is a standard **Kpt v1 package** — a directory containing:

- **`Kptfile` (`kpt.dev/v1`)** declaring `pipeline.mutators` and `pipeline.validators`.
- **Kubernetes YAML manifests** (workloads, CRDs, ConfigMaps, SOPS-encrypted Secrets).
- **`local-config` KRM objects** annotated with `config.kubernetes.io/local-config: "true"` (such as `ApplyFeature`, `FeatureDefinition`, and `ImportLock`). These drive rendering and validation but are **automatically stripped** before applying to Kubernetes.

When `kiln` or `kilnd` runs a package, it executes the same single-pass pipeline in memory:

1. **Load** `Kptfile`, all YAML files in the package directory, and any nested **Kpt subpackages** (subdirectories containing their own `Kptfile`, executed depth-first bottom-up).
2. **Apply optional per-cluster `configOverrides`** in memory (from `PackageDeployment.spec.configOverrides` or CLI `--override-file`, `--set-feature`, `--set-param`).
3. **Decrypt SOPS-encrypted `local-config` inputs ephemerally in memory** when a decrypter is active (`diff`, `apply`, `render --decrypt`, and `kilnd`). Default `kiln render` never decrypts SOPS resources.
4. **Execute `Kptfile` pipeline** in memory using Kiln's built-in Go KRM function registry (no containers spawned):
   - `ghcr.io/magraef/kiln-fn/apply-feature` — toggles features, validates OpenAPI/CEL parameters, synthesizes templates, and applies field patches
   - `ghcr.io/magraef/kiln-fn/pod-checksum` — computes ConfigMap/Secret content hashes on Pod templates (`kiln.dev/checksum-targets`) to trigger rollouts on config changes
   - `ghcr.io/magraef/kiln-fn/validate-features` — validates feature configurations and emits structured diagnostics
   - Upstream Kpt catalog functions (`ghcr.io/kptdev/krm-functions-catalog/*` and `gcr.io/kpt-fn/*`): `set-namespace`, `set-labels`, `set-annotations`, `search-replace`, `apply-replacements`, `apply-setters`
5. **Strip `local-config` resources**.
6. **Decrypt remaining SOPS Kubernetes `Secret` resources ephemerally in memory** right before `diff`/`apply` (zeroing secret byte buffers immediately afterward).
7. **Apply in waves via Server-Side Apply (SSA)** (`-10` CRDs, `-8` Namespaces, `-5` pre-hooks, `0` workloads, `5` post-hooks, `10` CustomResources matching a CRD group in the package), wait for health (`kstatus`), update compact inventory, and safely prune orphaned resources in reverse wave order.

See the [Built-in KRM Functions Reference](krm-functions-reference.md) for every function's schema and options.

---

## 3. Create or Import Your First Package

You can either import an existing Helm chart or start with a plain Kpt package.

### Option A: Import a Helm Chart

First, inspect a chart to preview its CRDs, hooks, non-deterministic template hazards, and candidate KRM features:

```bash
kiln import inspect helm \
  --repo https://grafana.github.io/helm-charts \
  --chart grafana \
  --version 8.5.0
```

Next, import the chart into a self-contained Kpt package:

```bash
kiln import helm \
  --repo https://grafana.github.io/helm-charts \
  --chart grafana \
  --version 8.5.0 \
  --namespace monitoring \
  --release-name grafana \
  --output ./packages/grafana
```

> [!TIP]
> Both `--chart` and `--repo` accept OCI chart URIs (`oci://...`), and omitting `--version` automatically resolves the latest stable semver tag (semver ranges like `--version '^1.16.0'` also work):
> ```bash
> kiln import inspect helm --chart oci://quay.io/jetstack/charts/cert-manager
> kiln import helm \
>   --chart oci://quay.io/jetstack/charts/cert-manager \
>   --namespace cert-manager \
>   --extract-name \
>   --extract-param replicas:replicaCount \
>   --extract-param leaderElectionNamespace:global.leaderElection.namespace \
>   -o ./packages/cert-manager
> ```
> - `--extract-name` traces Helm's `Release.Name` into `# kpt-set: ${name}` comments driven by `config/params.yaml`.
> - `--extract-param <name>:<helmPath>` (or `<helmPath>`) traces arbitrary base Helm values into `# kpt-set:` comments and `config/params.yaml`.
> - `--crds-as-feature` wraps static `crds/` chart CRDs into a toggleable `crds` feature (`config/crds.yaml`, `functions/feature-crds.yaml`) so one package can install CRDs on Cluster A and skip them on Cluster B.
> - `--chart` also supports local `.tgz` archives and local chart directories (add `--build-dependencies` if subcharts aren't unpacked yet). Pass `-f values.yaml` or `--set key=val` for baseline values, or `--extract-feature ingress` to select specific features instead of `--auto-features=true`.

The generated package contains:

```text
packages/grafana/
├── Kptfile                  # Standard kpt.dev/v1 pipeline wiring features, setters, checksums & validation
├── import-lock.yaml         # Provenance & integrity hashes (local-config)
├── resources/               # Importer-owned baseline rendered KRM manifests
├── config/                  # User-owned ApplyFeature configs & optional params.yaml (local-config)
├── functions/               # Generated FeatureDefinition blueprints (local-config)
├── extra/                   # (Optional) User-owned extra manifests & custom functionConfigs (preserved on update)
└── secrets/                 # (Optional) User-owned SOPS-encrypted Secrets (preserved on update)
```

Once imported, **Helm is no longer needed** to render, diff, or deploy the package. When a newer upstream chart is released, regenerate importer-tracked files in `resources/` and `functions/feature-*.yaml` while preserving your `config/` feature toggles, additively merging `config/params.yaml`, keeping `extra/` and `secrets/` untouched, preserving custom `Kptfile` mutators, and validating the full merged pipeline in memory:

```bash
# Preview and validate changes first
kiln import update ./packages/grafana --version 8.6.0 --dry-run

# Apply upstream chart update
kiln import update ./packages/grafana --version 8.6.0
```

---

### Option B: Import a Kustomize Directory or Plain YAML Manifests

Kiln also imports Kustomize overlays (local directories or Git repositories) and plain Kubernetes YAML files, directories, HTTP(S) URLs, or Git paths into canonical Kpt packages tracked by `import-lock.yaml`:

```bash
# Import a local Kustomize overlay (or Git repo with --subpath / --ref)
kiln import kustomize ./overlays/prod --namespace apps -o ./packages/web-app

# Import plain YAML files, directories, or HTTP(S) manifest URLs
kiln import yaml ./manifests/ https://example.com/install.yaml --namespace apps -o ./packages/plain-app

# Import an upstream Kpt package (OCI, Git, or local dir — including deploy/kilnd itself!)
kiln import kpt oci://ghcr.io/magraef/kiln/kilnd:v0.1.0 -o ./packages/operators/kilnd
# Or from Git:
# kiln import kpt https://github.com/magraef/kiln.git --subpath deploy/kilnd --ref main -o ./packages/operators/kilnd

# Safely regenerate resources/ and functions/ later while preserving extra/, config/, secrets/, and custom Kptfile steps
kiln import update ./packages/web-app
kiln import update ./packages/operators/kilnd --dry-run
```

> [!TIP]
> **Private Git repositories:** When importing from or updating a private Git repo via `kiln import kustomize`, `kiln import yaml --repo`, or `kiln import update`, the CLI automatically uses your local Git credentials (`ssh-agent` / `~/.ssh` keys + `known_hosts` for SSH URLs; `KILN_GIT_TOKEN` or `git credential fill` for HTTPS URLs). You can customize or disable this in [`~/.kiln/config.yaml`](#local-cli-configuration-kilnconfigyaml).

---

### Option C: Create a Minimal Package from Scratch

If you want a fast, offline package to test every workflow in this guide, create `./packages/demo`:

```bash
mkdir -p packages/demo/{resources,config,features}
```

**`packages/demo/Kptfile`**

```yaml
apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: demo
pipeline:
  mutators:
    - name: feature-ingress
      image: ghcr.io/magraef/kiln-fn/apply-feature:v0.1.0
      configPath: config/ingress.yaml
    - name: common-labels
      image: ghcr.io/kptdev/krm-functions-catalog/set-labels:v0.2.0
      configMap:
        app.kubernetes.io/part-of: kiln-demo
  validators:
    - name: validate-features
      image: ghcr.io/magraef/kiln-fn/validate-features:v0.1.0
```

**`packages/demo/resources/namespace.yaml`**

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: kiln-demo
```

**`packages/demo/resources/configmap.yaml`**

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: demo-config
  namespace: kiln-demo
data:
  greeting: "hello from kiln"
```

**`packages/demo/config/ingress.yaml`** *(user-owned feature toggle)*

```yaml
apiVersion: fn.kiln.dev/v1alpha1
kind: ApplyFeature
metadata:
  name: ingress
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  definitionRef: features/ingress.yaml
  enabled: false
  params:
    host: ""
```

**`packages/demo/features/ingress.yaml`** *(feature blueprint with required OpenAPI schema)*

```yaml
apiVersion: fn.kiln.dev/v1alpha1
kind: FeatureDefinition
metadata:
  name: ingress
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  description: Expose the demo service via an Ingress
  schema:
    openAPIV3Schema:
      type: object
      required:
        - host
      properties:
        host:
          type: string
  resources:
    - template:
        apiVersion: networking.k8s.io/v1
        kind: Ingress
        metadata:
          name: demo-ingress
          namespace: kiln-demo
        spec:
          rules:
            - host: ${params.host}
              http:
                paths:
                  - path: /
                    pathType: Prefix
                    backend:
                      service:
                        name: demo-svc
                        port:
                          number: 80
```

---

## 4. Configure Features, Validate & Render Locally

### Inspect & Toggle Features

List all features defined in a package (supports `-o text|yaml|json`):

```bash
kiln feature list ./packages/demo
```

Enable a feature and pass typed parameters (nested dot-paths like `--param tls.enabled=true` are supported):

```bash
kiln feature enable ./packages/demo ingress --param host=demo.local
```

If a required parameter is missing or fails schema/CEL validation, `kiln feature enable` rejects the change immediately before modifying `config/ingress.yaml`.

To turn a feature back off while keeping its saved parameters:

```bash
kiln feature disable ./packages/demo ingress
```

### Validate the Package

Run all `Kptfile` mutators and validators and print structured diagnostics (`-o text|yaml|json`):

```bash
kiln validate ./packages/demo
```

### Render to Stdout

Evaluate the `Kptfile` pipeline in memory without mutating any files on disk:

```bash
kiln render ./packages/demo
```

Useful flags (the override flags also work on `validate`, `diff`, and `apply`):

- `--include-local-config` — include `local-config: "true"` objects in the rendered YAML output.
- `--decrypt` — decrypt SOPS secrets (including encrypted `local-config` inputs) in memory when printing to stdout (off by default to prevent accidental secret leaks).
- `--override-file <path>` — apply in-memory overrides from a YAML list/stream of `ConfigOverride` entries or directly from a `PackageDeployment` manifest containing `spec.configOverrides`.
- `--set-feature <name>.enabled=true|false` (or `<name>=true|false`) — toggle an `ApplyFeature` in memory without editing files on disk.
- `--set-param <key>=<val>` (targets `ConfigMap/package-params`), `<name>:<key>=<val>`, or `<Kind>/<Name>:<key>=<val>` — override parameter values in memory.

```bash
# Preview per-cluster overrides locally without editing the package
kiln render ./packages/cert-manager \
  --set-feature crds.enabled=false \
  --set-param name=cert-manager-b \
  --set-param replicas=2
```

---

## 5. Manage Secrets Safely with SOPS + `age`

Kiln uses pure-Go `age` + AES-256-GCM SOPS v3 decryption. Plaintext secrets are **never written to disk** and decrypted buffers are wiped from memory immediately after use.

### 1. Generate an `age` Key Pair

```bash
mkdir -p ~/.config/sops/age
age-keygen -o ~/.config/sops/age/keys.txt
# Copy the printed public key (age1...)
```

### 2. Encrypt a Kubernetes `Secret` into Your Package

Place custom secrets in `secrets/` (so `kiln import update` never touches them) and encrypt only `data` / `stringData` with `sops`:

```bash
mkdir -p packages/demo/secrets
cat <<'EOF' > packages/demo/secrets/secret.enc.yaml
apiVersion: v1
kind: Secret
metadata:
  name: demo-secret
  namespace: kiln-demo
type: Opaque
stringData:
  apiKey: super-secret-value
EOF

sops --encrypt --in-place \
  --age <YOUR_AGE_PUBLIC_KEY> \
  --encrypted-regex '^(data|stringData)$' \
  packages/demo/secrets/secret.enc.yaml
```

You can safely commit `packages/demo/secrets/secret.enc.yaml` to Git.

> [!TIP]
> **Encrypted `local-config` inputs:** You can also SOPS-encrypt `local-config: "true"` `functionConfig` files (for example, an `ApplyFeature` or parameter `ConfigMap` containing sensitive values). During `kiln diff`, `kiln apply`, `kiln render --decrypt`, and `kilnd` reconciliation, Kiln decrypts SOPS-encrypted `local-config` nodes ephemerally in memory **before** running `Kptfile` mutators, then zeroes the decrypted buffers afterward. Default `kiln render` (without `--decrypt`) never decrypts SOPS files.

### 3. Configure Key Discovery for `kiln`

When a package contains a SOPS-encrypted manifest, `kiln diff`, `kiln apply`, and `kiln render --decrypt` resolve your `age` private key in this order:

1. `--sops-age-key-file <path>` CLI flag
2. `SOPS_AGE_KEY` environment variable (raw private key text, ideal for CI secrets)
3. `SOPS_AGE_KEY_FILE` environment variable (path to key file)
4. `sops.ageKeyFile` in [`~/.kiln/config.yaml`](#local-cli-configuration-kilnconfigyaml)
5. `$XDG_CONFIG_HOME/sops/age/keys.txt` (defaults to `~/.config/sops/age/keys.txt`)

### Security Safeguards

- `kiln render ./packages/demo` keeps SOPS `Secret` and encrypted `local-config` manifests **encrypted** unless `--decrypt` is explicitly passed.
- `kiln diff ./packages/demo` decrypts in memory to compute an accurate SSA dry-run diff, then **redacts** all `Secret` `data`/`stringData` values as `<redacted:sha256:...>` before printing.

---

## 6. Deploy Directly or from CI (`diff`, `apply`, `destroy`)

### 1. Preview Changes with Live SSA Dry-Run Diff

```bash
kiln diff ./packages/demo --namespace kiln-demo --exit-code
```

- Uses live Kubernetes Server-Side Apply dry-run against your current kubeconfig (or pass `--kubeconfig` / `--context`).
- With `--exit-code`: exits **`0`** if no drift/changes, **`2`** if changes or prunes are pending, and **`1`** on error.
- Accepts `--override-file`, `--set-feature`, and `--set-param` to diff cluster-specific overrides from CI.
- Automatically handles not-yet-installed CRDs and Namespaces gracefully during pre-apply diffs.

### 2. Apply with Wave Ordering, Health Wait & Pruning

```bash
kiln apply ./packages/demo \
  --namespace kiln-demo \
  --prune \
  --wait \
  --timeout 5m
```

What `kiln apply` does automatically:

1. **Multi-wave ordering:**
   - Wave `-10`: `CustomResourceDefinition` objects (waits for `Established=True` and refreshes the RESTMapper)
   - Wave `-8`: `Namespace` objects
   - Wave `-5`: Pre-install/pre-upgrade hooks (translated from Helm hooks)
   - Wave `0`: Standard workloads, Services, RBAC, webhooks, and ConfigMaps/Secrets
   - Wave `5`: Post-install/post-upgrade hooks
   - Wave `10`: CustomResources whose API group matches a CRD defined in the same package (for example, a `ClusterIssuer` bundled alongside `cert-manager` CRDs), ensuring controllers and webhooks are healthy before CRs are applied
   - Any resource can override its wave explicitly via `kiln.dev/apply-wave: "<integer>"`.
2. **Server-Side Apply + ownership tracking:** Stamps `kiln.dev/managed-by` and `kiln.dev/owner` and tracks the package inventory (including wave number) in a compact ConfigMap (`kiln-inv-<package>`).
3. **Health checks (`--wait`, default `true`):** Waits for `Deployment`, `StatefulSet`, `DaemonSet`, `Job`, `Pod`, `Service`, and CRDs via `kstatus` before advancing waves.
4. **Safe pruning (`--prune`, default `true`):** Deletes resources removed from the package in **reverse wave order** (so wave `10` CRs are pruned before wave `0` controllers/webhooks and wave `-10` CRDs), verifying `kiln.dev/owner` first. CRDs (`--prune-crds=false`) and Namespaces (`--prune-namespaces=false`) are **protected by default**.

Test pruning live by disabling the `ingress` feature and re-applying:

```bash
kiln feature disable ./packages/demo ingress
kiln apply ./packages/demo --namespace kiln-demo --prune --wait
# Ingress/demo-ingress is pruned; ConfigMap & Secret remain intact
```

### 3. Clean Up a Package (`kiln destroy`)

Remove all cluster resources tracked in the package's inventory (again protecting CRDs and Namespaces unless `--prune-crds` / `--prune-namespaces` are explicitly set):

```bash
kiln destroy ./packages/demo --namespace kiln-demo
# Preview first with --dry-run
```

### Example: GitHub Actions CI/CD Push Pipeline

```yaml
name: Deploy with Kiln
on:
  pull_request:
  push:
    branches: [main]

jobs:
  kiln:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-go@v5
        with:
          go-version-file: go.mod

      - name: Build kiln
        run: go build -o /usr/local/bin/kiln ./cmd/kiln

      - name: Validate package
        run: kiln validate ./packages/demo

      - name: Diff on PR
        if: github.event_name == 'pull_request'
        env:
          KUBECONFIG: ${{ secrets.KUBECONFIG_PATH }}
          SOPS_AGE_KEY: ${{ secrets.SOPS_AGE_KEY }}
        run: kiln diff ./packages/demo --namespace kiln-demo

      - name: Apply on main
        if: github.ref == 'refs/heads/main' && github.event_name == 'push'
        env:
          KUBECONFIG: ${{ secrets.KUBECONFIG_PATH }}
          SOPS_AGE_KEY: ${{ secrets.SOPS_AGE_KEY }}
        run: kiln apply ./packages/demo --namespace kiln-demo --prune --wait --timeout 5m
```

---

## 7. Publish & Pull Immutable Packages via OCI (`kiln pkg`)

Publishing Kpt packages as OCI artifacts gives you immutable SHA-256 digests, deterministic tarballs, and semver-based rollouts without needing Git credentials in your cluster.

### Push a Package

```bash
kiln pkg push ./packages/demo oci://ghcr.io/my-org/kiln-demo:v1.0.0 \
  --revision "$(git rev-parse HEAD)" \
  --username "$GITHUB_ACTOR" \
  --password "$GITHUB_TOKEN"
```

> [!NOTE]
> For local plain-HTTP registries (e.g., `localhost:5000`), pass `--insecure`. You can also authenticate with a bearer token via `--token`.

### Pull a Package (Exact Tag, Digest, or Semver Constraint)

```bash
# Pull exact tag
kiln pkg pull oci://ghcr.io/my-org/kiln-demo:v1.0.0 -o ./out/demo

# Pull highest matching semver tag
kiln pkg pull oci://ghcr.io/my-org/kiln-demo --semver '^1.0.0' -o ./out/demo
```

`kiln pkg pull` verifies the artifact's SHA-256 digest and guards against tar path traversal and oversized archives before unpacking.

---

## 8. Continuous GitOps with `kilnd`

`kilnd` runs inside your cluster watching **only** two lightweight CRDs (`PackageSource` and `PackageDeployment`). It never caches cluster workloads in memory, uses pure-Go `go-git` (no `git` binary needed) and `oras-go` for OCI, and runs inside a hardened `gcr.io/distroless/static:nonroot` image (~25–50 MiB RAM).

### 8.1 Build the Distroless Controller Image

Build and push (or load into `kind`/`k3d`) the static distroless image from the included [`build/Dockerfile`](../build/Dockerfile):

```bash
docker build -f build/Dockerfile -t ghcr.io/my-org/kilnd:v0.1.0 .
docker push ghcr.io/my-org/kilnd:v0.1.0
```

For a local `kind` or `k3d` cluster, you can load the image directly without a remote registry:

```bash
# kind
kind load docker-image ghcr.io/my-org/kilnd:v0.1.0

# k3d
k3d image import ghcr.io/my-org/kilnd:v0.1.0
```

### 8.2 Bootstrap a Cluster (`kiln bootstrap`)

Install the `kiln-system` namespace, Kiln CRDs (`packagesources.kiln.dev`, `packagedeployments.kiln.dev`, `functionsources.kiln.dev`), RBAC, and the `kilnd` Deployment in one command:

```bash
kiln bootstrap \
  --namespace kiln-system \
  --image ghcr.io/my-org/kilnd:v0.1.0
```

Optionally seed an initial root `PackageSource` and App-of-Apps `PackageDeployment` at bootstrap time:

```bash
# OCI source tracking semver ^1.0.0 with registry auth & SOPS decryption
kiln secret create oci ghcr-creds --server ghcr.io --username "$GITHUB_ACTOR" --password-env GITHUB_TOKEN
kiln secret create sops-age sops-age --generate
kiln bootstrap \
  --namespace kiln-system \
  --image ghcr.io/my-org/kilnd:v0.1.0 \
  --source-url oci://ghcr.io/my-org/platform-root \
  --source-semver '^1.0.0' \
  --source-secret ghcr-creds \
  --root-path . \
  --sops-secret sops-age

# Or a private Git monorepo source over SSH
kiln secret create git-ssh git-ssh-secret --private-key-file ~/.ssh/id_ed25519 --ssh-host github.com
kiln bootstrap \
  --namespace kiln-system \
  --image ghcr.io/my-org/kilnd:v0.1.0 \
  --source-url ssh://git@github.com/my-org/cluster-config.git \
  --source-ref main \
  --source-secret git-ssh-secret \
  --root-path ./clusters/prod \
  --sops-secret sops-age
```

> [!TIP]
> Pass `--dry-run` to preview bootstrap resources without modifying the cluster, or `--package-dir ./deploy/kilnd` if you customized the embedded manifests in [`deploy/kilnd/`](../deploy/kilnd/). Secrets created with `kiln secret create` are applied outside `kiln-bootstrap`'s prune inventory, so re-running `kiln bootstrap` will never prune them.
>
> **Self-managing `kilnd`:** Because `deploy/kilnd` is a full feature-driven Kpt package (`ui`, `wasm`, `leader-election`, `single-namespace`), you can import it into your GitOps repo with `kiln import kpt`, customize it in `config/` and `extra/` (e.g. Ingress, OIDC, NetworkPolicy), and add a `PackageDeployment` (`force: true`, `wait: false`) inside your root App-of-Apps package so `kilnd` upgrades and reconciles itself from Git.

### 8.3 Configure `PackageSource` (OCI & Git)

#### Option 1: OCI `PackageSource` (Recommended)

Supports `ref.semver`, `ref.tag`, or `ref.digest`. For private registries, point `secretRef` to either a standard `kubernetes.io/dockerconfigjson` Secret or an Opaque Secret containing `username`/`password` or `token`:

```bash
kiln secret create oci ghcr-creds \
  --namespace kiln-system \
  --server ghcr.io \
  --username "$GITHUB_ACTOR" \
  --password-env GITHUB_TOKEN
# Or from an existing Docker config.json:
# kiln secret create oci ghcr-creds --from-docker-config ~/.docker/config.json
```

```yaml
apiVersion: kiln.dev/v1alpha1
kind: PackageSource
metadata:
  name: demo-oci
  namespace: kiln-system
spec:
  interval: 2m
  oci:
    url: oci://ghcr.io/my-org/kiln-demo
    ref:
      semver: "^1.0.0"     # Or use `tag: v1.0.0` or `digest: sha256:...`
    secretRef:
      name: ghcr-creds
    # insecure: true       # Uncomment only for plain-HTTP dev registries
```

#### Option 2: Git `PackageSource` (Pure-Go `go-git`)

Supports `ref.branch`, `ref.tag`, or `ref.commit`, plus `sparsePath` to extract only a single directory subtree from a monorepo:

- **HTTPS auth Secret keys:** `username` + `password`, or `token`
- **SSH auth Secret keys:** `identity` (or `sshPrivateKey`), optional `identityPassword` (or `passphrase`), optional `sshUser` (defaults to `git`), and recommended `known_hosts`

```bash
# Example HTTPS token Secret (reads from env or --token-file so tokens never enter shell history)
kiln secret create git-token git-creds \
  --namespace kiln-system \
  --username x-access-token \
  --token-env GIT_PAT

# Example SSH auth Secret (auto-scans host keys with --ssh-host, or pass --known-hosts-file)
kiln secret create git-ssh git-ssh-secret \
  --namespace kiln-system \
  --private-key-file ~/.ssh/id_ed25519 \
  --ssh-host github.com
```

```yaml
apiVersion: kiln.dev/v1alpha1
kind: PackageSource
metadata:
  name: platform-git
  namespace: kiln-system
spec:
  interval: 2m
  git:
    url: https://github.com/my-org/platform-packages.git
    ref:
      branch: main         # Or `tag: v1.0.0` or `commit: <40-char-sha>`
    sparsePath: packages
    secretRef:
      name: git-creds
      # namespace: kiln-system   # Optional: reference a global Secret in kiln-system from another namespace
```

> [!NOTE]
> **Global shared Secrets (`kiln-system`):** `PackageSource` (Git/OCI), `PackageDeployment` (`decryption.secretRef`), and `FunctionSource` all support an optional `secretRef.namespace`. A resource in any user namespace may reference Secrets in its **own** namespace or in the controller's global namespace (`kiln-system`, configurable via `--global-secret-namespace`), and is strictly denied from referencing Secrets in any other user namespace.

### 8.4 Configure `PackageDeployment`

If your package contains SOPS-encrypted secrets, create an `age` key Secret in the same namespace as the `PackageDeployment` (any key ending in `.agekey`, named `keys.txt`, or containing `AGE-SECRET-KEY-` is loaded):

```bash
# Import an existing age private key
kiln secret create sops-age sops-age \
  --namespace kiln-system \
  --key-file "$HOME/.config/sops/age/keys.txt"

# Or upload your resolved local SOPS age key (~/.kiln/config.yaml, SOPS_AGE_KEY_FILE, or ~/.config/sops/age/keys.txt)
kiln secret create sops-age sops-age \
  --namespace kiln-system \
  --from-local

# Or generate a fresh X25519 age keypair (prints the age1... public key for .sops.yaml)
kiln secret create sops-age sops-age \
  --namespace kiln-system \
  --generate
```

Now create a `PackageDeployment` that references your `PackageSource`. Notice how `configOverrides` lets you customize `ApplyFeature` toggles and `ConfigMap` parameter files (such as `config/params.yaml`) per cluster **without duplicating or forking the package** (optional `apiVersion` and `namespace` fields disambiguate targets if needed), and `dependsOn` enforces App-of-Apps rollout ordering:

```yaml
apiVersion: kiln.dev/v1alpha1
kind: PackageDeployment
metadata:
  name: demo-prod
  namespace: kiln-system
spec:
  sourceRef:
    name: demo-oci
  path: "."                     # Subpath within the source artifact (e.g. "./packages/demo")
  targetNamespace: kiln-demo
  interval: 5m
  retryInterval: 30s
  timeout: 5m
  prune: true
  wait: true
  # dependsOn:
  #   - name: base-infra        # Wait until base-infra reports Ready=True
  decryption:
    provider: sops
    secretRef:
      name: sops-age
  configOverrides:
    - kind: ApplyFeature
      name: ingress
      patch:
        spec:
          enabled: true
          params:
            host: demo.prod.example.com
    - kind: ConfigMap
      name: package-params
      patch:
        data:
          replicas: "2"
```

Deleting a `PackageDeployment` triggers the `kiln.dev/finalizer`, which cleanly prunes all owned resources in reverse wave order (respecting CRD/Namespace protections) before removing the custom resource.

### 8.5 Embedded Web UI (`:8082`)

`kilnd` includes an optional, zero-dependency server-rendered web UI embedded directly inside the controller binary (no separate UI pod, Redis, or database). It listens on `:8082` by default and is exposed via `Service/kilnd` (`port: 8082`).

#### Access Locally via Port-Forward

```bash
kubectl -n kiln-system port-forward svc/kilnd 8082:8082
# Open http://localhost:8082
```

#### Capabilities

- **Live SSE updates (`/events`):** Deployment and source status updates stream automatically without polling.
- **Deployments overview (`/`):** Health status, active revision, inventory counts, and one-click **Sync All**.
- **Deployment detail (`/deployments/<ns>/<name>`):**
  - **Resources & Live Inspector:** On-demand (cacheless) Kubernetes resource inspection (with `Secret` data redacted) and live **Pod Logs** viewer.
  - **Live SSA Diff:** Server-Side Apply dry-run drift view against the cluster (with redacted Secrets).
  - **Rollout History & Rollback:** Inspect `status.history`, trigger one-click **Rollback** to a previous revision, or **Resume** tracking latest.
  - **Events:** Recent Kubernetes events for the deployment.
- **Sources (`/sources`):** View `PackageSource` revisions/digests, trigger **Sync**, or **Suspend / Resume**.

#### Configuration & Security

- **Read-only mode:** Pass `--ui-read-only=true` (or set `params.readOnly: true` in `deploy/kilnd`'s `config/ui.yaml`) to disable all mutating UI actions (Sync, Suspend/Resume, Rollback).
- **Disable completely:** Pass `--ui-bind-address=0` (or disable the `ui` feature in `deploy/kilnd`).
- **Authentication:** The embedded UI intentionally has no built-in login layer. For remote access beyond `kubectl port-forward`, put it behind an authenticating Ingress/reverse proxy (e.g. Traefik + OIDC middleware) and restrict port `8082` with a `NetworkPolicy`.

### 8.6 Observe Status, Events & Metrics

Check reconciliation status, active revision, and events:

```bash
kubectl -n kiln-system get packagesources,packagedeployments
kubectl -n kiln-system describe packagedeployment demo-prod
kubectl -n kiln-system logs deploy/kilnd
```

`kilnd` exposes structured JSON logs on stdout, health probes on `:8081` (`/healthz`, `/readyz`), and Prometheus metrics on `:8080/metrics`:

- `kiln_reconcile_duration_seconds{controller,result}` — histogram of reconcile durations (`success`, `error`, `noop`, `suspended`, `requeue`)
- `kiln_package_ready{namespace,name}` — `1` when `PackageDeployment` is Ready, `0` otherwise
- `kiln_source_ready{namespace,name}` — `1` when `PackageSource` is Ready, `0` otherwise
- `kiln_resources_managed{namespace,name}` — count of resources currently tracked in `.status.inventory`
- `kiln_ui_http_requests_total{method,route,status_class}`, `kiln_ui_http_request_duration_seconds{method,route}`, `kiln_ui_sse_subscribers`, `kiln_ui_sse_dropped_events_total` — embedded UI HTTP & SSE telemetry

#### `kilnd` Default Pod Resources & Runtime Flags

The bundled [`deploy/kilnd`](../deploy/kilnd/resources/deployment.yaml) manifest ships with `requests: 50m CPU / 64Mi memory`, `limits: 200m CPU / 256Mi memory`, `GOMEMLIMIT=200MiB`, a `1 GiB` artifact cache (`--cache-max-bytes=1073741824`), and a `1536Mi` `/tmp` `emptyDir` volume.

| Flag | Default | Description |
|---|---|---|
| `--metrics-bind-address` | `:8080` | Prometheus metrics bind address (`0` to disable) |
| `--health-probe-bind-address` | `:8081` | `/healthz` and `/readyz` probe bind address |
| `--pprof-bind-address` | `""` | Optional pprof bind address (e.g. `127.0.0.1:6060`; disabled by default, also via `KILN_PPROF_BIND_ADDRESS`) |
| `--log-level` | `info` | Structured JSON log level: `debug`, `info`, `warn`, `error` (also via `LOG_LEVEL`) |
| `--concurrency` | `2` | Maximum concurrent reconciles per controller |
| `--namespace` | `""` | Restrict controller watch to a single namespace |
| `--cache-dir` | `$TMPDIR/kiln-cache` | Bounded digest-keyed artifact cache & ephemeral git storage |
| `--cache-max-bytes` | `1073741824` (1 GiB) | Maximum on-disk artifact cache size |
| `--leader-elect` | `false` | Enable leader election lease |
| `--leader-election-id` | `kilnd.kiln.dev` | Leader election lease name |

---

## 9. Running Unit & Real-K3s Integration Tests

### Fast Local Checks (No Docker Required)

```bash
make check
```

Runs `gofmt`, `go vet ./...`, `go test -race ./...` (including the `cmd/kilnd` dependency isolation guard verifying zero Helm/Kustomize/Testcontainers imports), and builds `bin/kiln` and `bin/kilnd`.

### Real Kubernetes Integration Suite (Docker + Testcontainers K3s)

With Docker running, execute the end-to-end Kubernetes integration test suite:

```bash
make test-integration
```

This spins up an ephemeral K3s cluster (`rancher/k3s:v1.31.4-k3s1`, overridable via `KILN_E2E_K3S_IMAGE`) and validates:

1. **CLI push path:** CRD + CustomResource wave ordering, SOPS decryption + diff redaction, zero-drift re-diff, feature enable/disable pruning, and `kiln destroy`.
2. **Bootstrap + OCI semver GitOps:** `kiln bootstrap`, live cacheless `kilnd` manager, OCI `^1.0.0` resolution, SOPS + `configOverrides`, automatic semver upgrade, and finalizer prune-on-delete.
3. **Pure-Go Git + `dependsOn`:** `go-git` `sparsePath` source polling and parent-before-child `PackageDeployment` ordering.

---

## 10. Annotations & Quick Command Reference

### Supported Resource Annotations

| Annotation | Example Value | Purpose |
|---|---|---|
| `config.kubernetes.io/local-config` | `"true"` | Marks package-local KRM config; never applied to the cluster |
| `kiln.dev/apply-wave` | `"-5"`, `"10"` | Overrides default apply wave (`-10` CRDs, `-8` Namespaces, `-5` pre-hooks, `0` workloads, `5` post-hooks, `10` package-defined CRs) |
| `kiln.dev/prune` | `"disabled"` | Prevents Kiln from pruning/deleting a resource even if removed from the package (also auto-mapped from Helm's `helm.sh/resource-policy: keep`) |
| `kiln.dev/replace-immutable` | `"true"` | Recreates immutable objects (e.g., `Job`) when their desired spec hash changes |
| `kiln.dev/checksum-targets` | `"app-config,app-secret"` | Drives `pod-checksum` annotations on Pod templates for automatic rollouts |

### CLI Cheat Sheet

```bash
# Import & upgrade Helm charts, Kustomize overlays, or plain YAML manifests
kiln import inspect helm --repo <url> --chart <name> [--version <ver>]
kiln import helm --repo <url> --chart <name> --namespace <ns> [--auto-params=true|false] [--extract-name] [--extract-param <name>:<path>] [--crds-as-feature] -o <pkg-dir>
kiln import helm --chart oci://<oci-chart> --namespace <ns> -o <pkg-dir>
kiln import kustomize <dir-or-git-url> [--subpath <path>] [--ref <ref>] [--namespace <ns>] [--load-restrictor rootOnly|none] -o <pkg-dir>
kiln import yaml <path-or-url...> [--repo <git-url> --ref <ref> --subpath <path>] [--namespace <ns>] [-R=true|false] -o <pkg-dir>
kiln import kpt <oci-or-git-or-dir> [--subpath <path>] [--ref <ref>] [--semver '<range>'] [--insecure] -o <pkg-dir>
kiln import update <pkg-dir> [--version <ver>] [--ref <ref>] [--dry-run] [--force]

# Feature toggles & local evaluation
kiln feature list <pkg-dir> [-o text|yaml|json]
kiln feature enable <pkg-dir> <feature> [--param key=val ...]
kiln feature disable <pkg-dir> <feature>
kiln validate <pkg-dir> [-o text|yaml|json] [--override-file <file>] [--set-feature <f>=true|false] [--set-param <k>=<v>]
kiln render <pkg-dir> [--include-local-config] [--decrypt] [--sops-age-key-file <path>] [--override-file <file>] [--set-feature <f>=true|false] [--set-param <k>=<v>]

# Direct / CI cluster delivery (all accept [--kubeconfig <path>] [--context <ctx>])
kiln diff <pkg-dir> [-n <ns>] [--exit-code] [--sops-age-key-file <path>] [--override-file <file>] [--set-feature <f>=true|false] [--set-param <k>=<v>] [--kubeconfig <path>] [--context <ctx>]
kiln apply <pkg-dir> [-n <ns>] [--prune] [--wait] [--timeout 5m] [--dry-run] [--sops-age-key-file <path>] [--override-file <file>] [--set-feature <f>=true|false] [--set-param <k>=<v>] [--kubeconfig <path>] [--context <ctx>]
kiln destroy <pkg-dir> [-n <ns>] [--prune-crds] [--prune-namespaces] [--dry-run] [--kubeconfig <path>] [--context <ctx>]

# OCI package registry
kiln pkg push <pkg-dir> oci://<registry>/<repo>:<tag> [--revision <sha>] [--insecure]
kiln pkg pull oci://<registry>/<repo>[:<tag>] [--semver '<range>'] -o <out-dir>

# GitOps controller bootstrap, secrets & rollbacks (all accept [--kubeconfig <path>] [--context <ctx>])
kiln secret create git-ssh <name> [-n kiln-system] --private-key-file <path> (--known-hosts-file <path> | --ssh-host <host>) [--passphrase-file <path> | --passphrase-env <VAR>] [--export] [--dry-run]
kiln secret create git-token <name> [-n kiln-system] [--username <user>] (--token-file <path> | --token-env <VAR>) [--export] [--dry-run]
kiln secret create oci <name> [-n kiln-system] (--from-docker-config <path> | --server <host> --username <user> (--password-file <path> | --password-env <VAR>)) [--export] [--dry-run]
kiln secret create sops-age <name> [-n kiln-system] (--generate | --from-local | --key-file <path> | --key-env <VAR>) [--key-name age.agekey] [--export] [--dry-run]
kiln bootstrap [--namespace kiln-system] [--image <img:tag>] [--source-url <url>] [--source-semver '<range>' | --source-ref <ref>] [--source-secret <name>] [--root-path <path>] [--sops-secret <name>]
kiln rollout history <deployment> [-n <ns>] [-o table|json]
kiln rollout undo <deployment> [-n <ns>] [--to <index|sha>] [--wait] [--timeout 5m]
kiln rollout resume <deployment> [-n <ns>] [--wait] [--timeout 5m]
```

For deeper guides and reference documentation, see:

- [Multi-Cluster Reuse, Composition & Parameter Propagation](multi-cluster-and-composition.md)
- [Rollout History & Rollback](rollout-history-and-rollback.md)
- [Built-in KRM Functions Reference](krm-functions-reference.md)
- [Writing & Running Custom KRM Functions (WASI / `wazero`)](custom-functions.md)
- [Helm-to-Package & KRM Function Generator](helm-importer.md)
