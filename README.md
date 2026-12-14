<p align="center">
  <img src="docs/assets/kiln-logo.png" alt="Kiln logo" width="160"/>
</p>

<h1 align="center">Kiln — Kpt-native GitOps Engine</h1>

<p align="center">
  <strong>A lightweight, strictly Kpt-compliant package execution engine with a CLI, Helm-to-KRM function generator and low-overhead GitOps controller.</strong>
</p>

> Ready to try Kiln? Start with the [Getting Started Guide](docs/getting-started.md), explore [Multi-Cluster Reuse, Composition & Parameter Propagation](docs/multi-cluster-and-composition.md), browse the [Built-in KRM Functions Reference](docs/krm-functions-reference.md), or write your own in [Custom KRM Functions (WASI / `wazero`)](docs/custom-functions.md).

## Overview

The goal of Kiln is to build a lightweight GitOps engine strictly around the [Kpt v1](https://kpt.dev) and [KRM Functions Specification](https://kpt.dev/book/04-using-functions/00-creating-functions), combining the composability of Kpt packages with the operational ergonomics of Argo CD and Kluctl—without their runtime resource overhead.

The central idea is simple:

**Standard Kpt packages are the single source of truth. The CLI and controller execute their `Kptfile` pipelines using the exact same Go deployment engine.**

Instead of inventing a proprietary package manifest or running Helm inside the cluster, Kiln operates directly on upstream-compatible Kpt packages where **everything—workloads, feature configurations, generated feature blueprints and provenance locks—is a valid KRM resource**.

Existing Helm charts, Kustomize configurations and plain Kubernetes manifests are imported into Kpt packages through dedicated CLI adapters (`kiln import`). During Helm import, Kiln can trace chart `.Values` to **generate parameterized KRM feature functions** (complete with OpenAPI/CEL required-parameter validation, conditional resource synthesis and targeted field mutations) as well as **base parameter setters** (`# kpt-set:` comments driven by `config/params.yaml`).

Once imported, the package has zero runtime dependency on Helm or its upstream chart repository. It can be rendered with either `kiln render` or upstream `kpt fn render`, committed to Git (or pushed as an OCI artifact) and reconciled continuously across multiple clusters.

The system consists of three major building blocks:

- **Import CLI (`kiln import`):** Converts Helm charts into self-contained Kpt packages with generated KRM feature functions, base parameter setters, and reproducible `ImportLock` upgrades.
- **Deployment CLI (`kiln`):** Configures features, renders `Kptfile` pipelines with per-cluster overrides, validates, diffs and applies Kpt packages locally or in CI.
- **GitOps controller (`kilnd`):** Continuously reconciles Kpt packages from Git repositories and OCI registries with minimal CPU and memory overhead.

## Installation

Install the latest `kiln` CLI release on Linux or macOS (`amd64` / `arm64`, with automatic SHA-256 checksum verification):

```sh
curl -fsSL https://raw.githubusercontent.com/magraef/kiln/main/scripts/install.sh | sh
```

Pin a specific release version or install directory:

```sh
curl -fsSL https://raw.githubusercontent.com/magraef/kiln/main/scripts/install.sh | sh -s -- -v v0.1.0 -b /usr/local/bin
```

---

## Design principles

### 1. Strict Kpt v1 & KRM Functions compliance

Kiln follows the Kpt reference architecture directly rather than introducing competing configuration DSLs:

- **`Kptfile` (`kpt.dev/v1`) is the sole pipeline orchestrator:** All package mutators and validators live in `Kptfile` under `pipeline.mutators` and `pipeline.validators`. `Kptfile` remains 100% valid against the upstream Kpt v1 schema, and nested Kpt subpackages are executed depth-first (bottom-up).
- **Everything is a KRM resource (`local-config`):** Feature inputs (`ApplyFeature`), parameter ConfigMaps (`config/params.yaml`), generated feature definitions (`FeatureDefinition`) and `ImportLock` metadata are standard KRM objects annotated with `config.kubernetes.io/local-config: "true"`. Both `kpt live` and `kiln` automatically exclude `local-config` resources when applying to a cluster.
- **Standard `ResourceList` contract:** Every mutator and validator implements the official `config.kubernetes.io/v1` `ResourceList` specification (`sigs.k8s.io/kustomize/kyaml/fn/framework`), emitting structured diagnostic `Results` (`severity`, `resourceRef`, `field.path`).

### 2. Packages are the source of truth

A committed Kpt package contains everything needed to reproduce the desired Kubernetes resources.

`kilnd` never downloads Helm charts, resolves external chart dependencies or interprets Helm Go templates at runtime. It only fetches and executes Kpt packages.

### 3. Import once, generate KRM functions, deploy everywhere

External configuration formats are supported through import-time adapters.

When importing a Helm chart, Kiln renders the baseline resources and uses **sentinel-instrumented differential rendering** to generate KRM feature definitions, typed `ApplyFeature` configs, and optional `# kpt-set:` base parameter setters—preserving high-level feature toggles and parameter propagation without keeping Helm in the deployment lifecycle.

### 4. One Go execution engine with in-process KRM functions

`kiln` and `kilnd` share the exact same Go execution engine.

While `Kptfile` references standard OCI function images (preserving 100% compatibility with `kpt fn render`), `kiln` and `kilnd` resolve built-in Kiln functions and common Kpt catalog functions (`set-namespace`, `set-labels`, `set-annotations`, `search-replace`, `apply-replacements`, `apply-setters`) through an **in-process Go registry**—executing them directly on in-memory `kyaml` `RNode` trees with zero containers and sub-millisecond overhead.

### 5. Minimal controller footprint

`kilnd` is engineered for constrained homelabs, edge nodes and high-density clusters alike (~25–50 MiB RAM):

- No Helm or Kustomize SDKs compiled into `kilnd`.
- No cluster-wide informer caches on managed workload resources.
- No nested container runtimes (Docker-in-Docker / containerd sidecars) in the controller pod.
- Single-pass, in-memory `ResourceList` pipeline with revision short-circuiting.

---

## Kpt Reference Alignment: Functions vs. Engine Delivery

Following Kpt's architectural split between **`kpt fn` (pure, hermetic KRM transformations)** and **`kpt live` (cluster delivery, SSA and inventory)**, every capability in Kiln has a clear boundary:

| Capability | Kpt Layer | Implementation in Kiln |
|---|---|---|
| **Feature toggles, required params & resource synthesis** | `Kptfile` `pipeline.mutators` | `ghcr.io/magraef/kiln-fn/apply-feature` (in-process Go in `kiln`/`kilnd`; OCI image for `kpt fn render`). |
| **Labels, namespace, replacements, setters** | `Kptfile` `pipeline.mutators` | Upstream `krm-functions-catalog` images mapped to native in-process `kyaml` Go implementations. |
| **ConfigMap / Secret pod rollout checksums** | `Kptfile` `pipeline.mutators` | `ghcr.io/magraef/kiln-fn/pod-checksum` recomputes pod template hash annotations after config mutations. |
| **Custom third-party / org logic** | `Kptfile` `pipeline.mutators` / `validators` | Sandboxed pure-Go WASM (`wazero`) / CEL at runtime, or containerized KRM functions hydrated in CI. |
| **Parameter & cross-resource policy checks** | `Kptfile` `pipeline.validators` | OpenAPI v3 + CEL (`x-kubernetes-validations`) and KRM schema validators emitting `ResourceList.results`. |
| **SOPS secret decryption** | **Engine pre-apply stage** *(never persisted to disk)* | **Intentional Kpt safeguard:** `kpt fn render` writes `ResourceList` mutations back to disk/Git. Running SOPS decryption in-memory inside the engine right before diff/SSA ensures plaintext secrets are never written to the package tree. |
| **Source fetch, ordered SSA, `kstatus`, inventory & prune** | **Engine delivery layer** (`kiln apply` / `kilnd`) | Equivalent to `kpt live`—requires Kubernetes API access, which hermetic KRM functions never have. |

---

## Architecture

```mermaid
flowchart TB
    subgraph Import["Import time (CLI / CI)"]
        Helm["Helm charts"]
        Kustomize["Kustomize"]
        YAML["Plain YAML"]
        Adapters["Import adapters +\nSentinel Function Generator"]
        Helm --> Adapters
        Kustomize --> Adapters
        YAML --> Adapters
        Adapters --> Package["Standard Kpt package\n(Kptfile + KRM resources + local-config)"]
    end

    Source["Git repository / OCI registry"]
    Package --> Source

    subgraph Execution["Deployment time"]
        CLI["Deployment CLI (kiln)"]
        Controller["GitOps controller (kilnd)"]
        Source --> Controller
        CLI --> Engine["Shared Go execution engine"]
        Controller --> Engine
        Engine --> Pipeline["Kptfile pipeline\n(In-memory Go / WASM KRM mutators & validators)"]
        Pipeline --> SOPS["In-memory SOPS decryption\n(ephemeral pre-apply stage)"]
        SOPS --> Filter["Strip local-config resources"]
        Filter --> Apply["Ordered SSA / Inventory / Prune"]
    end

    Apply --> Cluster["Kubernetes cluster"]
```

### Import adapters

Import adapters convert external configuration formats into strictly valid Kpt packages.

| Adapter | Input | Output |
|---|---|---|
| Helm | Helm chart, version, values & feature specs | Base KRM resources + generated `FeatureDefinition`s + typed `ApplyFeature` `functionConfig`s + `ImportLock` |
| Kustomize | Kustomize directory or Git overlay | Built KRM resources + `Kptfile` + `ImportLock` |
| YAML | Plain Kubernetes manifests (files, dirs, URLs, Git) | KRM resources + `Kptfile` + `ImportLock` |
| Kpt | Upstream Kpt package (OCI, Git, or local dir — including `deploy/kilnd`) | Managed upstream `resources/` & `functions/` + user-owned `config/` + `ImportLock` |

See the [Helm-to-Package & KRM Function Generator Guide](docs/helm-importer.md) for the full specification of client-only Helm rendering, sentinel parameter tracing and reproducible `kiln import update` upgrades.

### Deployment CLI (`kiln`)

The CLI works directly on Kpt packages locally and in CI:

```bash
kiln feature list ./packages/grafana
kiln feature enable ./packages/grafana ingress --param host=grafana.homelab.lan
kiln render ./packages/grafana        # Non-destructive Kptfile pipeline evaluation to stdout
kiln validate ./packages/grafana      # Runs Kptfile mutators + validators + OpenAPI checks
kiln diff ./packages/grafana          # Live Server-Side Apply dry-run diff
kiln apply ./packages/grafana         # Ordered SSA + health wait + inventory prune
kiln secret create sops-age sops-age --generate   # Provision Git/OCI/SOPS secrets for kilnd
kiln fn init ./fn && kiln fn build ./fn           # Author custom WASI KRM functions
kiln bootstrap --source-url ... --root-path ...   # Install kilnd and seed App-of-Apps
```

Because packages follow the Kpt v1 specification, users can also run upstream `kpt fn render ./packages/grafana` at any time.

### GitOps controller (`kilnd`)

The controller continuously reconciles Kpt packages from Git repositories and OCI registries:

- Watches `PackageSource` revisions and short-circuits unchanged commits/digests.
- Extracts only the target package subtree.
- Applies optional per-cluster `functionConfig` overrides in memory.
- Executes the package's `Kptfile` pipeline via the in-process KRM function engine.
- Decrypts SOPS secrets in memory, strips `local-config` objects and applies via Kubernetes SSA.
- Tracks compact `.status.inventory`, assesses `kstatus` health and prunes orphaned resources.
- Includes an optional, zero-dependency embedded web UI on `:8082` with live SSE updates, on-demand resource inspection & pod logs, live SSA diff, rollout history/rollback, and `--ui-read-only` / `--ui-bind-address=0` controls ([details](docs/getting-started.md#85-embedded-web-ui-8082)).

---

## Lightweight controller design

Most GitOps controllers consume hundreds of megabytes to multiple gigabytes of RAM due to cluster-wide informer caches, full Git clones in memory and Helm/container subprocess spikes.

`kilnd` is designed from day one for low memory, low CPU and minimal API server load:

1. **Cacheless target client (no cluster-wide informers):** `controller-runtime` informers watch *only* Kiln's own CRDs (`PackageSource`, `PackageDeployment`). Managed workload resources (`Deployment`, `Secret`, `ConfigMap`, CRDs, etc.) are never cached cluster-wide; `kilnd` uses Server-Side Apply and scoped `GET` / `PartialObjectMetadata` requests only for resources listed in `.status.inventory`.
2. **In-process KRM function registry (zero containers):** Known KRM function images in `Kptfile` map directly to compiled-in Go `kyaml/fn/framework` processors (plus pure-Go `wazero` WASM modules), eliminating Docker-in-Docker sidecars and process fork overhead.
3. **Strict binary dependency isolation:** Heavy authoring SDKs (`helm.sh/helm/v3`, Kustomize build libraries) live strictly inside `internal/importer` and are never linked into `cmd/kilnd` (enforced by CI dependency tests).
4. **Revision short-circuiting:** When the source revision matches `status.lastAppliedRevision` and the drift-check interval has not elapsed, reconciliation exits immediately with zero YAML parsing or API calls.
5. **Shallow sparse Git & first-class OCI transport:** Git sources extract shallow (`depth=1`), sparse subtrees onto bounded `tmpfs`, while OCI package artifacts pull tiny compressed tarballs over plain HTTP registry APIs.
6. **Single-pass in-memory `ResourceList` pipeline:** YAML manifests are parsed once into `kyaml` `RNode` slices, transformed through `Kptfile` mutators/validators in memory, decrypted in memory and streamed to SSA—zero temp plaintext files. Decrypted secret byte buffers are zeroed immediately after apply.
7. **Compact `.status.inventory` & `GOMEMLIMIT`:** Inventory stores only compact `group/kind/namespace/name` + hash references on `PackageDeployment.status`, and `GOMEMLIMIT` (~80–85% of pod limit) reclaims transient AST memory immediately after reconciliation bursts.

---

## Kpt-Native Package Model & Generated Feature Functions

A Kiln package is a 100% valid Kpt package containing KRM resources and `local-config` function configurations:

```text
grafana/
├── Kptfile                           # Standard kpt.dev/v1 package & pipeline definition
├── import-lock.yaml                  # KRM ImportLock (local-config: "true")
├── resources/                        # Importer-owned baseline KRM manifests
│   ├── namespace-grafana.yaml
│   ├── serviceaccount-grafana.yaml
│   ├── configmap-grafana.yaml
│   ├── deployment-grafana.yaml
│   └── service-grafana.yaml
├── config/                           # User-owned KRM functionConfigs (local-config: "true")
│   ├── params.yaml                   # Optional base parameter ConfigMap for apply-setters
│   ├── ingress.yaml
│   └── persistence.yaml
├── functions/                        # Importer-generated FeatureDefinitions (local-config: "true")
│   ├── feature-ingress.yaml
│   └── feature-persistence.yaml
├── extra/                            # User-owned additional resources & custom functionConfigs
│   └── dashboards.yaml
└── secrets/                          # SOPS-encrypted Kubernetes Secrets
    └── admin-credentials.enc.yaml
```

### 1. `Kptfile` (Standard `kpt.dev/v1`)

All transformations and validations are wired into the standard `Kptfile` pipeline:

```yaml
apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: grafana
pipeline:
  mutators:
    - name: feature-ingress
      image: ghcr.io/magraef/kiln-fn/apply-feature:v0.1.0
      configPath: config/ingress.yaml
    - name: feature-persistence
      image: ghcr.io/magraef/kiln-fn/apply-feature:v0.1.0
      configPath: config/persistence.yaml
    - name: set-labels
      image: ghcr.io/kptdev/krm-functions-catalog/set-labels:v0.2.0
      configMap:
        app.kubernetes.io/part-of: observability
    - name: recompute-pod-checksums
      image: ghcr.io/magraef/kiln-fn/pod-checksum:v0.1.0
  validators:
    - name: validate-features
      image: ghcr.io/magraef/kiln-fn/validate-features:v0.1.0
```

### 2. User-Facing `functionConfig` (`config/ingress.yaml`)

Users enable features and supply required parameters through standard KRM `functionConfig` objects marked `config.kubernetes.io/local-config: "true"`:

```yaml
apiVersion: fn.kiln.dev/v1alpha1
kind: ApplyFeature
metadata:
  name: ingress
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  definitionRef: functions/feature-ingress.yaml
  enabled: true
  params:
    host: grafana.homelab.example.com   # Validated as REQUIRED when enabled: true
    className: cilium
    tls:
      enabled: true
      secretName: grafana-tls           # Validated as REQUIRED when tls.enabled: true
```

### 3. Importer-Generated `FeatureDefinition` (`functions/feature-ingress.yaml`)

During `kiln import helm`, the adapter traces how `.Values` flow into rendered Kubernetes resources and generates a `FeatureDefinition` KRM blueprint (`local-config: "true"`):

```yaml
apiVersion: fn.kiln.dev/v1alpha1
kind: FeatureDefinition
metadata:
  name: ingress
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  schema:
    openAPIV3Schema:
      type: object
      required: [host]
      properties:
        host:
          type: string
          format: hostname
          description: External DNS hostname for Grafana Ingress
        className:
          type: string
          default: nginx
        tls:
          type: object
          properties:
            enabled: { type: boolean, default: false }
            secretName: { type: string }
      x-kubernetes-validations:
        - rule: "!self.tls.enabled || size(self.tls.secretName) > 0"
          message: "params.tls.secretName is required when params.tls.enabled is true"

  # Synthesized into ResourceList when enabled: true; idempotently pruned when enabled: false
  resources:
    - template:
        apiVersion: networking.k8s.io/v1
        kind: Ingress
        metadata:
          name: grafana
          annotations:
            kiln.dev/feature: ingress
        spec:
          ingressClassName: ${params.className}
          rules:
            - host: ${params.host}
              http:
                paths:
                  - path: /
                    pathType: Prefix
                    backend:
                      service:
                        name: grafana
                        port: { number: 80 }
      patches:
        - when: "params.tls.enabled"
          op: set
          path: spec.tls
          value:
            - hosts: ["${params.host}"]
              secretName: ${params.tls.secretName}

  # Applied to base resources/ when enabled: true; reverted to defaultValue when enabled: false
  mutations:
    - target:
        kind: ConfigMap
        name: grafana
      op: set
      path: data.GF_SERVER_ROOT_URL
      value: "https://${params.host}/"
      defaultValue: "http://localhost:3000/"
```

Because templates and `defaultValue`s live inside `functions/feature-*.yaml` (`local-config: "true"`), toggling a feature `true -> false -> true` is **100% reversible and idempotent**, whether evaluated non-destructively in memory (`kiln render` / `kilnd`) or persisted in-place on disk (`kpt fn render`).

---

## Execution lifecycle

Both `kiln` and `kilnd` run the exact same pipeline:

```text
1. Load Kpt package into KRM ResourceList (resources/ + config/ + functions/ + secrets/)
       |
2. Apply optional per-deployment functionConfig overrides in memory
       |
3. Decrypt SOPS-encrypted local-config function inputs (if any) in memory
       |
4. Execute Kptfile pipeline.mutators in order (in-process Go / WASM processors)
       |
5. Execute Kptfile pipeline.validators & fail closed on any error Result
       |
6. Strip all resources annotated with config.kubernetes.io/local-config: "true"
       |
7. Decrypt remaining SOPS Kubernetes Secret resources in memory
       |
8. Calculate desired state and live SSA diff
       |
9. Apply via Kubernetes Server-Side Apply (ordered waves: CRDs/NS -> Pre-hooks -> Workloads -> Post-hooks -> Package CRs)
       |
10. Assess resource health (kstatus semantics) & clear secret byte buffers
       |
11. Update compact inventory and safely prune orphaned resources
```

---

## Deployment, Inventory & Secrets Management

### Server-Side Apply & Inventory

Kubernetes Server-Side Apply is the sole deployment mechanism:

- Stable field manager identity (`kiln.dev/<namespace>-<name>`).
- Ordered apply waves (CRDs `-10`, Namespaces `-8`, pre-hooks `-5`, workloads `0`, post-hooks `5`, package-defined CustomResources `10`, with reverse-wave pruning).
- Compact inventory (`group/kind/namespace/name` + wave + hash) tracked directly on `PackageDeployment.status.inventory`.
- Ownership-verified pruning (verifies both inventory membership and management labels before deleting).

Kiln manages SSA and inventory directly in-engine rather than shelling out to `kpt live apply`, avoiding duplicate `ResourceGroup` CRDs and CLI subprocess overhead inside `kilnd`.

### SOPS Secrets

SOPS + `age` decryption is built into the Go engine:

- Supports SOPS-encrypted Kubernetes `Secret` manifests (`*.enc.yaml`) and encrypted `local-config` `functionConfig` files.
- Pure-Go `age` decryption in memory with zero external binaries and zero plaintext files ever written to disk or Git.
- Modular secret provider interface (`internal/secrets`).

---

## GitOps CRDs, App-of-Apps and Bootstrapping

In-cluster reconciliation uses three lightweight CRDs: `PackageSource` (Git or OCI), `PackageDeployment`, and `FunctionSource` (admin-managed registry allowlist & pull credentials for custom WASI KRM functions). All `secretRef` fields support referencing either a Secret in the resource's own namespace or a shared global Secret in `kiln-system` (cross-user-namespace Secret references are denied).

Per-environment customization stays 100% Kpt-native by patching `functionConfig` objects (`spec.configOverrides`) in memory before executing `Kptfile`'s `pipeline`:

```yaml
apiVersion: kiln.dev/v1alpha1
kind: PackageSource
metadata:
  name: platform-repo
  namespace: kiln-system
spec:
  interval: 5m
  git:
    url: https://github.com/example/homelab-packages.git
    ref:
      branch: main
---
apiVersion: kiln.dev/v1alpha1
kind: PackageDeployment
metadata:
  name: grafana
  namespace: kiln-system
spec:
  interval: 10m
  sourceRef:
    name: platform-repo
  path: ./packages/grafana
  configOverrides:
    - kind: ApplyFeature
      name: ingress
      patch:
        spec:
          enabled: true
          params:
            host: grafana.prod.example.com
            tls:
              enabled: true
              secretName: grafana-prod-tls
    - kind: ConfigMap
      name: package-params
      patch:
        data:
          replicas: "2"
  decryption:
    provider: sops
    secretRef:
      name: sops-age-key
  prune: true
```

The exact same `PackageDeployment` file (or a standalone list of `ConfigOverride` entries) can be passed directly to the CLI via `--override-file`, alongside ad-hoc `--set-feature` and `--set-param` flags on `render`, `validate`, `diff`, and `apply`.

Packages also compose cleanly into **App-of-Apps** cluster repositories (`clusters/homelab/`), where a root `PackageDeployment` reconciles child `PackageDeployment` manifests with explicit `spec.dependsOn` ordering, independent health status and failure isolation. `kiln bootstrap` installs `kilnd` and applies the root package so the cluster reconciles itself from Git — and because `deploy/kilnd` is itself a feature-driven Kpt package (`kiln import kpt`), `kilnd` can even manage and upgrade itself as part of your root App-of-Apps.

---

## CI/CD workflow

### 1. Import an existing Helm chart & generate KRM feature functions

```bash
kiln import helm \
  --repo https://grafana.github.io/helm-charts \
  --chart grafana \
  --version 8.8.2 \
  --namespace monitoring \
  --extract-feature ingress \
  --extract-feature persistence \
  --extract-name \
  --extract-param replicas:replicas \
  --output ./packages/grafana
```

### 2. Configure features & validate locally

```bash
kiln feature enable ./packages/grafana ingress \
  --param host=grafana.homelab.example.com \
  --param tls.enabled=true \
  --param tls.secretName=grafana-tls

kiln render ./packages/grafana     # Or: kpt fn render ./packages/grafana
kiln validate ./packages/grafana
```

### 3. Commit to Git (or push OCI package)

```bash
git add packages/grafana
git commit -m "Import grafana Kpt package with generated KRM features"
git push
```

### 4. Deploy & update upstream safely

`kilnd` reconciles the committed package automatically (or run `kiln diff` / `kiln apply` directly, optionally with `--override-file`, `--set-feature`, and `--set-param`). When a new upstream chart version ships:

```bash
kiln import update ./packages/grafana --version 8.9.0
```

`kiln import update` regenerates importer-tracked files in `resources/` and `functions/feature-*.yaml` from `import-lock.yaml`, preserves your `config/*.yaml` feature toggles, additively merges `config/params.yaml`, preserves `extra/` and `secrets/` as well as custom `Kptfile` pipeline steps, and validates the full merged pipeline in memory.

---

## Repository layout

```text
cmd/
├── kiln/                      # CLI binary (importers + Kpt engine + feature/fn/secret/bootstrap/rollout CLI)
├── kilnd/                     # Lightweight GitOps controller (engine only; never imports importer/)
└── kiln-fn/                   # Standalone KRM function binaries (FROM scratch OCI images for `kpt fn render`)
    ├── apply-feature/
    ├── pod-checksum/
    └── validate-features/

api/
├── v1alpha1/                  # PackageSource, PackageDeployment, FunctionSource & ImportLock Go types
└── fn/v1alpha1/               # ApplyFeature & FeatureDefinition KRM functionConfig schemas

build/
├── Dockerfile                 # Multi-stage distroless container image for `kilnd`
└── Dockerfile.fn              # Multi-target `FROM scratch` container images for `kiln-fn/*`

deploy/
└── kilnd/                     # Embedded feature-driven Kpt package for `kilnd` (ui, wasm, leader-election, single-namespace)

internal/
├── config/                    # Optional local CLI configuration (~/.kiln/config.yaml)
├── pkgmodel/                  # Kptfile & KRM ResourceList loader, local-config filter
├── importer/                  # CLI-only adapters (NEVER imported by cmd/kilnd)
│   ├── helm/                  # Client-only Helm renderer + Sentinel KRM Function Generator
│   ├── kpt/                   # Upstream Kpt package importer (OCI, Git, local) with ImportLock updates
│   ├── kustomize/             # Kustomize overlay importer
│   └── yaml/                  # Plain Kubernetes YAML importer
├── krmfn/                     # Shared kyaml/fn/framework processors (used in-memory AND in cmd/kiln-fn/*)
│   ├── registry/              # Maps OCI function image URIs -> in-process Go / WASM processors
│   ├── applyfeature/          # Evaluates FeatureDefinition schemas, templates & mutations
│   ├── catalog/               # Native Go set-namespace, set-labels, apply-replacements, search-replace, apply-setters
│   ├── checksum/              # ConfigMap/Secret pod rollout annotation calculator
│   ├── validate/              # Feature schema & unresolved placeholder validator
│   └── wasm/                  # Pure-Go wazero sandboxed WASI KRM function runtime & cache
├── pipeline/                  # Executes Kptfile mutators & validators on in-memory ResourceList
├── secrets/
│   └── sops/                  # Pure-Go age + SOPS ephemeral in-memory decryption
├── source/                    # Shallow sparse Git & OCI package/WASM artifact fetchers
├── apply/                     # Ordered Server-Side Apply & live diff engine
├── inventory/                 # Compact .status.inventory & ownership-verified pruning
├── health/                    # On-demand kstatus health assessment
├── controller/                # Thin controller-runtime reconcilers (cacheless target client) & FunctionSource authorizer
└── ui/                        # Embedded lightweight web dashboard (:8082)
```

---

## Non-goals

Kiln is **not** intended to:

- Invent a proprietary package format incompatible with upstream `kpt`.
- Maintain Helm release Secrets or render Helm templates inside the cluster.
- Introduce a custom text-templating language for end users.
- Cache every cluster resource in controller memory or run DinD container sidecars inside `kilnd`.
- Persist decrypted SOPS secrets to disk during `fn render`.
- Depend on Redis, an external database or a mandatory web UI.

---

## Documentation

- [Getting Started Guide](docs/getting-started.md) — installation, `~/.kiln/config.yaml`, kubeconfig & context switching, first package, SOPS secrets, CLI `diff`/`apply`/`destroy`, OCI publishing, and `kilnd` GitOps setup
- [Multi-Cluster Reuse, Composition & Parameter Propagation](docs/multi-cluster-and-composition.md) — single-package multi-cluster overrides, adding custom resources (`extra/`, `secrets/`), Kpt subpackages, `apply-setters` vs `apply-replacements` vs `ApplyFeature`, and safe `kiln import update`
- [Writing & Running Custom KRM Functions (WASI / `wazero`)](docs/custom-functions.md) — authoring Go/TinyGo/Rust `wasip1` KRM functions (`kiln fn init|build|push`), local `--wasm-map` dev loop, `FunctionSource` CRDs, trust policy, and SOPS secret boundaries
- [Rollout History & Rollback](docs/rollout-history-and-rollback.md) — `status.history` retention, per-deployment `spec.pinnedRevision` rollbacks, cache-miss Git/OCI fallback, `kiln rollout history|undo|resume`, and embedded UI rollback workflow
- [Built-in KRM Functions Reference](docs/krm-functions-reference.md) — exact schemas, path selectors, and behavior for all compiled-in Kiln and Kpt catalog functions
- [Helm-to-Package & KRM Function Generator](docs/helm-importer.md) — architecture and internals of `kiln import helm` and `kiln import update`

---

## The vision

Kiln makes standard Kpt packages a complete, ergonomic and ultra-lightweight foundation for Kubernetes GitOps.

Import existing Helm charts once, automatically turn chart capabilities into validated KRM feature functions, customize through `Kptfile` pipelines and reconcile everywhere through one tiny Go engine.

**Import from anywhere. Transform with Kpt functions. Deploy with one engine. Reconcile with minimal overhead.**

---

## License

Kiln is licensed under the [Apache License 2.0](LICENSE).
