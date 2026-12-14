# Helm-to-Package & KRM Function Generator (`kiln import helm`)

- **Status:** Implemented
- **Component:** `internal/importer/helm` (CLI-only, linked into `cmd/kiln`, never `cmd/kilnd`)
- **Related:** [Root Architecture (`README.md`)](../README.md) · [Getting Started](getting-started.md) · [Multi-Cluster Reuse & Parameter Propagation](multi-cluster-and-composition.md) · [Built-in KRM Functions Reference](krm-functions-reference.md)

---

## 1. Purpose & Motivation

The Helm ecosystem offers thousands of mature Kubernetes charts, yet running Helm inside a GitOps controller introduces heavy memory spikes, live-cluster `lookup` non-determinism, opaque `values.yaml` diffs and bloated release `Secret` objects. Conversely, raw static `helm template` exports lose the high-level feature toggles and parameter validations (`ingress.host`, `persistence.size`, `prometheus.enabled`) that made the chart convenient to configure.

The **Helm-to-Package & KRM Function Generator** (`kiln import helm`) solves both problems while adhering **100% to the [Kpt v1](https://kpt.dev) and [KRM Functions Specification](https://kpt.dev/book/04-using-functions/00-creating-functions)**:

1. **At import / CI time**, it fetches an upstream Helm chart, renders baseline KRM manifests in strict client-only mode, traces how chart `.Values` (and `Release.Name`) flow into rendered Kubernetes resources via **Sentinel-Instrumented Differential Rendering**, and generates:
   - Baseline KRM manifests in `resources/` (with optional `# kpt-set:` inline setter comments when `--extract-name` or `--extract-param` is used).
   - **Generated KRM `FeatureDefinition` blueprints** (`functions/feature-*.yaml`, marked `config.kubernetes.io/local-config: "true"`) encoding OpenAPI v3 + CEL required-parameter validations, conditional KRM resource templates (including optional static `crds/` via `--crds-as-feature`) and reversible field mutations.
   - **Typed KRM `ApplyFeature` `functionConfig` inputs** (`config/*.yaml`, marked `local-config: "true"`) and an optional **base parameter `ConfigMap`** (`config/params.yaml`, `metadata.name: package-params`) wired into `Kptfile`'s `pipeline.mutators`.
   - A KRM `ImportLock` (`import-lock.yaml`, marked `local-config: "true"`) capturing full provenance, `managedFiles`, `managedMutators`, and integrity hashes.
2. **At deployment / runtime**, Helm is completely absent. Both `kiln` / `kilnd` (in-memory via Go `kyaml/fn/framework`) and upstream `kpt fn render` (via tiny `FROM scratch` OCI function images) execute the exact same `Kptfile` pipeline.
3. **On upstream upgrades (`kiln import update`)**, the adapter deterministically regenerates only importer-tracked `managedFiles` (`resources/` and `functions/feature-*.yaml`) from `import-lock.yaml` while preserving user `config/*.yaml` feature configs, additively merging `config/params.yaml`, leaving `extra/` and `secrets/` untouched, preserving custom `Kptfile` pipeline steps in their exact relative order, and running full in-memory pipeline validation against the merged package.

---

## 2. Kpt Reference Compliance Principles

To ensure every imported package is a first-class, upstream-compatible Kpt package:

1. **Zero proprietary non-KRM files:** Every file in the generated package is either `Kptfile` (`kpt.dev/v1`) or a valid KRM resource (`apiVersion`, `kind`, `metadata`). Package-only configs (`ApplyFeature`, `FeatureDefinition`, `ImportLock`) carry `config.kubernetes.io/local-config: "true"` so `kpt live` and `kiln apply` / `kilnd` never apply them to the cluster.
2. **`Kptfile` `pipeline` is the sole transformation mechanism:** Feature toggles, parameter substitutions, label setters and rollout checksums are declared exclusively as `pipeline.mutators` and `pipeline.validators` in `Kptfile`.
3. **Reversible & idempotent under `kpt fn render`:** Because `kpt fn render` mutates a package directory in place on disk, generated feature functions never destructively delete their own blueprints. Feature resource templates and baseline `defaultValue`s live inside `functions/feature-*.yaml` (`local-config: "true"`), allowing users to toggle `enabled: true -> false -> true` infinitely with identical output in both `kpt fn render` and `kiln render`.
4. **SOPS secrets stay outside persisted `Kptfile` mutators:** Decryption runs in-memory inside the deployment engine immediately prior to diff/SSA so `kpt fn render` never persists plaintext secrets to disk or Git.

---

## 3. High-Level Import & Function Generation Pipeline

```mermaid
flowchart TB
    Source["Chart Source\n(HTTP Repo / OCI / .tgz / Dir)"] --> Fetcher["1. Chart Fetcher & Verifier\n(Resolve version, verify SHA-256 / OCI digest)"]
    Spec["CLI Flags / ImportLock\n(Base values + Feature specs + Capabilities)"] --> Analyzer["2. Schema & Template Analyzer\n(values.schema.json + @param docs + required/fail probes)"]
    Fetcher --> Analyzer

    Analyzer --> Renderer["3. Sentinel-Instrumented Helm Renderer\n(Base render + Sentinel feature renders + Double-render check + CRDs)"]
    Renderer --> Generator["4. AST Differ & KRM Function Generator\n(Back-trace sentinels -> FeatureDefinition + ApplyFeature + OpenAPI/CEL)"]
    Generator --> Normalizer["5. KRM Normalizer & Hook Translator\n(kyaml parse, strip Helm noise, map waves, detect sha256sum hooks)"]
    Normalizer --> Guard["6. Integrity & Checksum Guard\n(On update: verify managedTreeHash untouched)"]
    Guard --> Writer["7. Kpt Package Writer\n(Write Kptfile, resources/, functions/, config/, import-lock.yaml)"]
```

---

## 4. Detailed Stage Design

### 4.1 Stage 1 — Chart Acquisition & Provenance (`Fetcher`)

| Source Type | Example | Digest Recorded in `import-lock.yaml` |
|---|---|---|
| HTTP(S) Chart Repo | `--repo https://charts.jetstack.io --chart cert-manager --version 1.19.1` | Archive `sha256` verified against `index.yaml` |
| OCI Registry | `--chart oci://ghcr.io/prometheus-community/charts/kube-prometheus-stack --version 65.1.0` | OCI manifest digest (`sha256:...`) + archive `sha256` |
| Local Archive | `--chart ./downloads/cert-manager-v1.19.1.tgz` | Archive `sha256` |
| Local Directory | `--chart ./charts/my-service` | Deterministic directory tree `sha256` |

For unpacked local directories with unvendored `Chart.yaml` dependencies, `Fetcher` runs Helm's `downloader.Manager` only when `--build-dependencies` is passed; otherwise it fails fast with an actionable diagnostic.

---

### 4.2 Stage 2 — Parameter & Schema Discovery (`Analyzer`)

Before rendering, `Analyzer` builds a typed parameter model for each discovered or requested feature:

1. **Multi-level boolean toggle discovery:** Automatically discovers top-level and nested `.enabled` and `.install` feature groups (`server`, `server-ingress`, `controller-serviceMonitor`, `minio`, etc.), skipping inert toggles that produce zero KRM resource or field diffs.
2. **JSON Schema extraction (`values.schema.json`):** Extracts types (`string`, `integer`, `boolean`, `array`), `enum` constraints, `pattern`/`format` rules and `required` properties.
3. **`values.yaml` & `helm-docs` comment parsing:** Parses default values and `# --` / `# @param` comments into parameter `description` and `default` metadata.
4. **Template-assisted feature & parameter discovery (`Analyzer`):**
   - Scans `chrt.Templates` alongside `values.yaml` and `values.schema.json` to discover:
     - **Standard toggle groups** (`*.enabled`, `*.install`, `*.create`) with **all** sibling parameters: scalars, nullable scalars (`nullable: true` from `null` defaults or `values.schema.json`), arbitrary `{}` maps (`annotations`, `labels`, `podAnnotations`, `tls`, `dnsConfig`, `lifecycle`), and arbitrary `[]` object/string lists (`additionalContainers`, `initContainers`, `middlewares`, `services`, `entryPoints`).
     - **Standalone template-branched booleans** (e.g., `enableCertificateOwnerRef`, `dns01RecursiveNameserversOnly`) and **optional empty-string scalar toggles** (e.g., `dns01RecursiveNameservers: ""`).
     - **Top-level collection & map extension hooks** (e.g., `env: []`, `additionalVolumeMounts: []`, `additionalArguments: []`, `extraVolumes: []`, `extraVolumeMounts: []`, `resources: {}`, `nodeSelector: {}`, `tolerations: []`) as standalone `forEach`/`merge` features.
   - Scans `.Capabilities.APIVersions.Has "..."` checks (automatically exposing optional CRD capabilities like `monitoring.coreos.com/v1`), `required`/`fail` guards, and `sha256sum` ConfigMap/Secret rollout idioms.
   - Probes `engine.Render` with empty values on candidate required paths when `enabled=true`: if Helm's `{{ required "ingress.host is required!" .Values.ingress.host }}` fires, `Analyzer` automatically marks `host` as **required** in the generated `FeatureDefinition` OpenAPI schema and preserves the upstream validation message.

---

### 4.3 Stage 3 — Client-Only Sentinel-Instrumented Rendering (`Renderer`)

`Renderer` drives `helm.sh/helm/v3/pkg/engine` directly in memory with zero cluster access:

1. **Pinned `chartutil.Capabilities`:**
   - `KubeVersion` is explicitly pinned (e.g., `v1.32.0`, persisted in `import-lock.yaml`)—never read from the ambient `~/.kube/config`.
   - `APIVersions` combines core Kubernetes APIs with feature-declared APIs (e.g., `monitoring.coreos.com/v1/ServiceMonitor`, `gateway.networking.k8s.io/v1`).
2. **Strict Client-Only `engine.Engine`:**
   - Instantiates `engine.Engine{Strict: opts.Strict}` without a `rest.Config`, guaranteeing `lookup` always returns empty rather than leaking live cluster state.
3. **Double-Render Non-Determinism Check:**
   - Renders the base chart **twice back-to-back** (`pass1` vs `pass2`).
   - Any difference flags non-deterministic template functions (`randAlphaNum`, `uuidv4`, `now`, `genSelfSignedCert`) with exact `Kind/Name` and field path diagnostics (`--on-nondeterministic=[warn|error|ignore]`, default `warn`).
4. **Recursive CRD Collection:**
   - Walks `chrt.CRDObjects()` across the root chart and enabled subcharts (after `chartutil.ProcessDependencies`) and merges them with any `CustomResourceDefinition`s emitted from `templates/`.
5. **Sentinel Value Injection for Feature Renders:**
   - For each feature $f$ and its discovered parameters $P_f = \{p_1, \dots, p_k\}$, `Renderer` executes renders with **unique, syntax-valid sentinel values** so every downstream KRM field influenced by $p_i$ can be traced unambiguously:

   | Parameter Type | Sentinel Strategy | Why |
   |---|---|---|
   | `string` (general) | `"__kiln_param_<feature>_<param>__"` | Unambiguous exact or substring match |
   | `string` (DNS / hostname / URI) | `"kiln-param-<feature>-<param>.kiln.invalid"` | Passes chart regex / URL / `tpl` validations during render |
   | `integer` / `number` | Dual micro-renders with `31801` and `31802` | Distinguishes true parameter flow from coincidental literal constants (like port `80` or `1` replica) |
   | `quantity` (K8s resource/storage) | `"98765Mi"` | Valid Kubernetes `resource.Quantity` string |
   | `boolean` (nested sub-toggle) | Render both `false` and `true` | Isolates sub-blocks like `tls.enabled` into conditional `when:` patches |
   | `enum` (`ClusterIP \| LoadBalancer`) | Render each enum value | Captures exact per-variant `switch` patches |
   | `array` (string list, e.g., `additionalArguments`, `entryPoints`) | Paired 1-element sentinel lists (`["__kiln_arr_a_...__"]` / `["__kiln_arr_b_...__"]`) | Emits flat `forEach` + `listAppend` (or inline array substitution) |
   | `array` (object list, e.g., `env`, `extraVolumes`, `additionalContainers`) | Paired 1-element sentinel object lists (`[{"name": "kiln-a-..."}]` / `[{"name": "kiln-b-..."}]`) | Emits flat `forEach: params.<p>` + `op: listAppend` with `${item}` |
   | `object` (arbitrary map, e.g., `annotations`, `tls`, `resources`) | Paired 1-entry sentinel maps (`{"kiln-probe-k": "kiln-a-..."}` / `{"kiln-probe-k": "kiln-b-..."}`) | Emits `op: merge` gated by `size(params.<p>) > 0` |
   | `nullable` (`integer`/`string`/`boolean` with `null` default) | Typed sentinel probe; `default: null` in schema | Emits conditional patch gated by `params.<p> != null` |

---

### 4.4 Stage 4 — AST Differ & KRM Function Generator (`Generator`)

Let $R_{\text{base}}$ be the normalized `kyaml` `RNode` map for base values $V_{\text{base}}$, keyed by KRM identity $k = (\text{Group}, \text{Kind}, \text{Namespace}, \text{Name})$, and let $R_f$ be the sentinel-instrumented render for feature $f$.

`Generator` compares $R_{\text{base}}$ and $R_f$ to emit `functions/feature-<f>.yaml` (`kind: FeatureDefinition`) and `config/<f>.yaml` (`kind: ApplyFeature`):

#### 1. Added Resources ($k \in R_f \setminus R_{\text{base}}$) -> Parameterized Resource Templates
- Resources that appear only when feature $f$ is enabled (e.g., `Ingress/grafana`, `ServiceMonitor/cert-manager`, `PersistentVolumeClaim/data`) become entries under `spec.resources[]` in `FeatureDefinition`.
- Every sentinel occurrence inside the `RNode` tree is converted into a typed parameter expression (`${params.host}`, `${params.size}`), and `metadata.annotations["kiln.dev/feature"] = "<f>"` is attached so `apply-feature` can idempotently update or prune the resource when `enabled` changes.

#### 2. Mutated Base Resources ($k \in R_{\text{base}} \cap R_f,\; R_f[k] \neq R_{\text{base}}[k]$) -> Reversible Field Mutations
- `Generator` computes the field-level AST diff between $R_{\text{base}}[k]$ and $R_f[k]$:
  - **Scalar replacement:** `spec.replicas: 31801` (and `31802` on probe 2) -> `op: set`, `path: spec.replicas`, `value: "${params.replicas}"`, `defaultValue: <base>`.
  - **Substring interpolation:** `data.GF_SERVER_ROOT_URL: "https://kiln-param-ingress-host.kiln.invalid/login"` -> `op: set`, `path: data.GF_SERVER_ROOT_URL`, `value: "https://${params.host}/login"`, `defaultValue: "http://localhost:3000/login"`.
  - **Composable container & slice diffs:** Keyed list items (such as `containers[name=...]`) are diffed recursively rather than replaced whole-object, and additive scalar slices (`args`) emit individual `op: listAppend` (or `forEach` + `listAppend`) mutations so multiple features modifying the same container compose cleanly without clobbering each other.
  - **Map overlays & object lists:** Arbitrary map parameters emit `op: merge` (preserving baseline labels/annotations), while object-list parameters emit flat `forEach: params.<p>` + `op: listAppend` with `${item}`.

#### 3. Default-Enabled Subcomponents ($k \in R_{\text{base}} \setminus R_f$)
- When a chart enables a subcomponent by default (e.g., `alertmanager.enabled: true` in `kube-prometheus-stack`), `Generator` moves those resources into `functions/feature-alertmanager.yaml` and sets `enabled: true` in `config/alertmanager.yaml`—allowing users to disable it cleanly via `kiln feature disable`.

#### 4. Pod Rollout Checksum Replacement
- Many Helm charts annotate `Deployment`/`StatefulSet` pod templates with:
  ```yaml
  checksum/config: {{ include (print $.Template.BasePath "/configmap.yaml") . | sha256sum }}
  ```
- Static Helm output would leave a stale hash if a KRM function mutates `ConfigMap/grafana`!
- When `Normalizer` detects `checksum/*` pod annotations matching a package `ConfigMap` or `Secret`, it replaces the static hash annotation with a reference tracked by `ghcr.io/magraef/kiln-fn/pod-checksum:v0.1.0` and appends `pod-checksum` as the final mutator in `Kptfile`.

#### 5. Base Parameter Extraction (`--auto-params`, `--extract-name`, `--extract-param`)
- Many Helm values (such as `Release.Name`, `replicaCount`, `global.leaderElection.namespace`, or `updateStrategy.type`) are not boolean feature toggles — they are scalar base parameters propagated across many resources.
- By default (`--auto-params=true`), `DiscoverAutoBaseParams` scans non-feature scalar base values and annotates both core `resources/*.yaml` manifests and `functions/feature-*.yaml` resource templates via **dual-probe sentinel renders** (`kiln-a-*` vs `kiln-b-*`, paired distinct integers/numbers). Additional bindings can be added explicitly with `--extract-name` or `--extract-param <paramName>:<helmPath>`.
- Every field that varies deterministically with the probe receives an inline `# kpt-set:` comment directly on the YAML AST (for example, `name: cert-manager-controller # kpt-set: ${name}-controller`, `replicas: 1 # kpt-set: ${replicas}`, or `- --leader-election-namespace=kube-system # kpt-set: --leader-election-namespace=${leaderElectionNamespace}`).
- Kiln generates `config/params.yaml` (`apiVersion: v1`, `kind: ConfigMap`, `metadata.name: package-params`, `config.kubernetes.io/local-config: "true"`) with double-quoted scalar values pre-populated from chart defaults, and wires `apply-params` (`ghcr.io/kptdev/krm-functions-catalog/apply-setters:v0.2.0`) into `Kptfile`.
- Feature mutations (`apply-feature`) preserve all YAML comments (including `# kpt-set:` directives) across AST transformations, so `apply-params` runs reliably after `feature-*` mutators.
- Generated `config/<feature>.yaml` files also preserve `values.yaml` (`# --`) and `values.schema.json` descriptions as YAML head comments above each parameter.

#### 6. Static `crds/` Directory as a Toggleable Feature (`--crds-as-feature`)
- Charts that render CRDs from `templates/` behind a boolean toggle (like `cert-manager`'s `crds.enabled`) automatically receive a `crds` feature.
- Charts that ship static CRDs inside their `crds/` directory normally emit them into `resources/crds/`. Passing `--crds-as-feature` wraps those static CRDs into `functions/feature-crds.yaml` + `config/crds.yaml` (`enabled: true` by default), enabling a single package to install CRDs on Cluster A while disabling them on Cluster B.
- When a feature toggles individual map keys (such as `cert-manager`'s `crds.keep: false` removing `helm.sh/resource-policy` and `kiln.dev/prune`), `Generator` emits per-key removal patches (`metadata.annotations["helm.sh/resource-policy"]`) rather than wiping the entire `metadata.annotations` map.

---

### 4.5 Stage 5 — KRM Normalization & Helm Hook Translation (`Normalizer`)

Every `RNode` passes through deterministic sanitization:

1. **Multi-doc splitting & empty-node pruning:** Splits `---` streams, discards blank/comment-only YAML outputs and drops `NOTES.txt`.
2. **Helm metadata cleanup & prune-protection mapping:**
   - Strips `app.kubernetes.io/managed-by: Helm`, `heritage: Helm` and `helm.sh/chart` labels so cluster tools never confuse Kiln SSA objects with Helm releases (and minor version bumps don't touch every unchanged resource's labels).
   - Retains semantic labels (`app.kubernetes.io/name`, `app.kubernetes.io/instance`, `app.kubernetes.io/component`).
   - Maps `helm.sh/resource-policy: keep` to `kiln.dev/prune: disabled` so Helm-protected resources (like `cert-manager` CRDs) remain protected from Kiln pruning too.
3. **Helm Hook Mapping:**

   | Helm Hook Annotation | Default Importer Action | Rationale |
   |---|---|---|
   | `test`, `test-success`, `test-failure` | **Drop** (or retain via `--include-tests`) | Test pods must not run on every GitOps reconciliation |
   | `crd-install` | Strip hook annotation; write to `resources/crds/` (Wave `-10`) | Handled natively by Kiln's CRD-first SSA wave |
   | `pre-install`, `pre-upgrade` | Map to `kiln.dev/apply-wave: "-5"`, strip `helm.sh/hook*` | Runs and becomes healthy before Wave `0` workloads |
   | `post-install`, `post-upgrade` | Map to `kiln.dev/apply-wave: "5"`, strip `helm.sh/hook*` | Runs after Wave `0` workloads become healthy |
   | `pre-delete`, `post-delete` | **Warn & skip** | Pruning is declarative via inventory + Kubernetes GC |
   | `before-hook-creation` (`Job`) | Add `kiln.dev/replace-immutable: "true"` | Allows SSA engine to recreate immutable `Job` specs on revision changes |

4. **Canonical KRM formatting:** Orders top-level keys (`apiVersion`, `kind`, `metadata`, `spec`, `data`) consistently via `kyaml`.

---

### 4.6 Stage 6 & 7 — KRM-Identity File Layout & Package Output (`Writer`)

To prevent noisy delete+add Git diffs when upstream charts rename files inside `templates/`, filenames in `resources/` are derived deterministically from **KRM identity**:

- **CRDs:** `resources/crds/<metadata.name>.yaml`
- **Cluster-scoped resources:** `resources/<kind-lower>-<metadata.name>.yaml`
- **Namespaced resources:** `resources/<kind-lower>-<metadata.name>.yaml` (or `resources/<namespace>/<kind-lower>-<metadata.name>.yaml` when a chart spans multiple namespaces)

#### Complete Generated Package Example

```text
packages/grafana/
├── Kptfile                           # Standard kpt.dev/v1 pipeline orchestrator
├── import-lock.yaml                  # KRM ImportLock (local-config: "true")
├── resources/                        # Importer-managed baseline KRM manifests
│   ├── namespace-monitoring.yaml
│   ├── serviceaccount-grafana.yaml
│   ├── configmap-grafana.yaml
│   ├── deployment-grafana.yaml
│   └── service-grafana.yaml
├── config/                           # User-managed ApplyFeature functionConfigs (local-config: "true")
│   ├── ingress.yaml
│   └── persistence.yaml
└── functions/                        # Importer-generated FeatureDefinitions (local-config: "true")
    ├── feature-ingress.yaml
    └── feature-persistence.yaml
```

---

## 5. KRM Schemas: `Kptfile`, `ApplyFeature`, `FeatureDefinition` & `ImportLock`

### 5.1 Generated `Kptfile`

```yaml
apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: grafana
info:
  description: Imported from helm chart grafana-8.8.2
pipeline:
  mutators:
    - name: feature-ingress
      image: ghcr.io/magraef/kiln-fn/apply-feature:v0.1.0
      configPath: config/ingress.yaml
    - name: feature-persistence
      image: ghcr.io/magraef/kiln-fn/apply-feature:v0.1.0
      configPath: config/persistence.yaml
    - name: recompute-pod-checksums
      image: ghcr.io/magraef/kiln-fn/pod-checksum:v0.1.0
  validators:
    - name: validate-features
      image: ghcr.io/magraef/kiln-fn/validate-features:v0.1.0
```

### 5.2 User-Facing `ApplyFeature` (`config/persistence.yaml`)

```yaml
apiVersion: fn.kiln.dev/v1alpha1
kind: ApplyFeature
metadata:
  name: persistence
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  definitionRef: functions/feature-persistence.yaml
  enabled: false
  params:
    size: 10Gi
    storageClassName: ""
    accessModes:
      - ReadWriteOnce
```

### 5.3 Generated `FeatureDefinition` (`functions/feature-persistence.yaml`)

```yaml
apiVersion: fn.kiln.dev/v1alpha1
kind: FeatureDefinition
metadata:
  name: persistence
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  schema:
    openAPIV3Schema:
      type: object
      required: [size]
      properties:
        size:
          type: string
          pattern: "^[0-9]+(Mi|Gi|Ti)$"
          default: 10Gi
          description: PersistentVolumeClaim storage request
        storageClassName:
          type: string
          default: ""
          description: Optional Kubernetes StorageClass name
        accessModes:
          type: array
          items:
            type: string
            enum: [ReadWriteOnce, ReadWriteMany, ReadOnlyMany]
          default: [ReadWriteOnce]

  resources:
    - template:
        apiVersion: v1
        kind: PersistentVolumeClaim
        metadata:
          name: grafana
          namespace: monitoring
          annotations:
            kiln.dev/feature: persistence
        spec:
          accessModes: ${params.accessModes}
          resources:
            requests:
              storage: ${params.size}
      patches:
        - when: "size(params.storageClassName) > 0"
          op: set
          path: spec.storageClassName
          value: "${params.storageClassName}"

  mutations:
    - target:
        apiVersion: apps/v1
        kind: Deployment
        name: grafana
      op: set
      path: spec.template.spec.volumes[name=storage]
      value:
        name: storage
        persistentVolumeClaim:
          claimName: grafana
      defaultValue:
        name: storage
        emptyDir: {}
```

### 5.4 `ImportLock` (`import-lock.yaml`)

`import-lock.yaml` is also a valid `local-config` KRM resource so `kpt` tools accept it natively:

```yaml
apiVersion: kiln.dev/v1alpha1
kind: ImportLock
metadata:
  name: grafana
  annotations:
    config.kubernetes.io/local-config: "true"
upstream:
  type: helm
  repo: https://grafana.github.io/helm-charts
  chart: grafana
  version: 8.8.2
  digest: sha256:6b8e4f29c1a70d53e84b920f1a6d3c74e52b8901d4f6a3c8b72e1905a4d3c2f1
renderOptions:
  releaseName: grafana
  namespace: monitoring
  kubeVersion: v1.32.0
  apiVersions: []
  includeCRDs: true
  crdsAsFeature: false
  extractReleaseName: true
  hookPolicy: translate
  baseValues: {}
  paramSpecs:
    replicas:
      helmPath: replicas
      type: integer
      default: 1
  featureSpecs:
    ingress:
      enableValues:
        ingress.enabled: true
      params:
        host:
          helmPath: ingress.hosts[0]
          type: string
          format: hostname
          required: true
        className:
          helmPath: ingress.ingressClassName
          type: string
          default: nginx
        tls.enabled:
          helmPath: ingress.tls[0].enabled
          type: boolean
          default: false
        tls.secretName:
          helmPath: ingress.tls[0].secretName
          type: string
    persistence:
      enableValues:
        persistence.enabled: true
      params:
        size:
          helmPath: persistence.size
          type: quantity
          default: 10Gi
          required: true
        storageClassName:
          helmPath: persistence.storageClassName
          type: string
        accessModes:
          helmPath: persistence.accessModes
          type: array
integrity:
  managedTreeHash: sha256:94d1e7c3a8b205f619e4c8d7a3b102f5e6c9d8a4b71203f8e5c6d9a2b40173e5
  managedPaths:
    - resources/
    - functions/feature-ingress.yaml
    - functions/feature-persistence.yaml
  managedFiles:
    - functions/feature-ingress.yaml
    - functions/feature-persistence.yaml
    - resources/configmap-grafana.yaml
    - resources/deployment-grafana.yaml
    - resources/namespace-monitoring.yaml
    - resources/service-grafana.yaml
    - resources/serviceaccount-grafana.yaml
  managedMutators:
    - feature-ingress
    - feature-persistence
    - apply-params
```

> **Security rule:** Encrypted values files (`--values secrets/import-values.enc.yaml`) are recorded only by relative file path (`baseValuesFiles`), never serialized in plaintext into `import-lock.yaml`.

---

## 6. Execution Architecture: Dual In-Process + Standalone Kpt Compatibility

How does Kiln keep `kilnd` ultra-lightweight (~25–50 MiB RAM, zero containers) while staying 100% compatible with upstream `kpt fn render`?

1. **Shared `sigs.k8s.io/kustomize/kyaml/fn/framework` Implementation:**
   - `internal/krmfn/applyfeature` implements the standard Kpt `framework.ResourceListProcessor` interface in pure Go.
2. **In-Process Fast Path (`kiln` & `kilnd`):**
   - `internal/krmfn/registry` maps `ghcr.io/magraef/kiln-fn/apply-feature:v0.1.0` (as well as `pod-checksum`, `validate-features`, `set-namespace`, `set-labels`, `set-annotations`, `search-replace`, `apply-replacements`, `apply-setters`) directly to the compiled-in Go `ResourceListProcessor`.
   - Executing a `Kptfile` pipeline inside `kilnd` is a pure in-memory Go function call over `[]*yaml.RNode`—zero container pulls, zero DinD sidecars, zero YAML re-serialization between pipeline stages.
3. **Upstream `kpt fn render` Compatibility:**
   - Every generated `Kptfile` uses standard `kpt.dev/v1` syntax and official `ghcr.io/kptdev/krm-functions-catalog/*` / `ghcr.io/magraef/kiln-fn/*` image references, and every package-local config carries `config.kubernetes.io/local-config: "true"`.

---

## 7. Safe Upstream Upgrades (`kiln import update`)

```bash
kiln import update ./packages/grafana --version 8.9.0
```

### Ownership & Merge Rules

| Path | Owner | Behavior on `kiln import update` |
|---|---|---|
| Files listed in `integrity.managedFiles` (`resources/**`, `functions/feature-*.yaml`) | Importer | Verified against `managedTreeHash`, only previously tracked managed files are removed and regenerated (empty subdirs pruned); legacy lockfiles without `managedFiles` fall back to `managedPaths` |
| `import-lock.yaml` | Importer | Updated with new `version`, `digest`, `managedFiles`, `managedMutators`, and `managedTreeHash` |
| `config/*.yaml` (`ApplyFeature`) | **User** | **Never overwritten**—user `enabled` flags and `params` stay intact |
| `config/params.yaml` (`ConfigMap/package-params`) | **Additive merge** | Existing user values are preserved verbatim; any newly introduced upstream parameter keys are appended with their chart defaults |
| `Kptfile` | **Merged AST** | Importer-tracked mutators (recorded in `integrity.managedMutators`) are refreshed in place; user-authored mutators (even ones named `feature-*`!) and validators keep their exact relative position (before vs after the managed block) |
| `extra/**`, `secrets/**`, custom `functions/**` | **User** | **Never touched** |

### Upgrade Safety Checks

1. **Tamper check (`managedTreeHash`):** Refuses to overwrite manual edits in importer-managed files unless `--force` is specified. The error message guides users to place custom manifests in `extra/` or `secrets/`.
2. **Full `Kptfile` Pipeline Post-Update Verification (Normal & `--dry-run`):** Before returning (and without writing files in `--dry-run` mode), `kiln import update` constructs an in-memory overlay of the regenerated managed files + existing preserved user files (`config/`, `extra/`, `secrets/`, merged `Kptfile`) and runs the full `pipeline.Runner`:
   - If the new chart version added a required parameter on an enabled feature or renamed a target resource referenced by a user's `apply-replacements` / custom mutator, `kiln import update` surfaces structured KRM `Result` diagnostics immediately.

---

## 8. CLI UX

### 1. Discover candidate features & parameters (`kiln import inspect`)

```bash
kiln import inspect helm \
  --repo https://grafana.github.io/helm-charts \
  --chart grafana \
  --version 8.8.2
```

Outputs detected CRDs, hooks, non-deterministic templates (if any) and candidate feature groups (`ingress`, `persistence`, `serviceMonitor`, `sidecar-dashboards`) with their discovered parameter names, types and defaults.

### 2. Import chart & generate KRM functions (`kiln import helm`)

By default (`--auto-features=true`), `kiln import helm` automatically discovers and extracts all active boolean chart feature toggles into KRM `FeatureDefinition` and `ApplyFeature` resources:

```bash
# OCI chart with auto-features + base parameter extraction:
kiln import helm \
  --chart oci://quay.io/jetstack/charts/cert-manager \
  --namespace cert-manager \
  --extract-name \
  --extract-param replicas:replicaCount \
  --extract-param leaderElectionNamespace:global.leaderElection.namespace \
  --output ./packages/cert-manager

# Or extract specific features + wrap static crds/ as a feature:
kiln import helm \
  --repo https://grafana.github.io/helm-charts \
  --chart grafana \
  --version 8.8.2 \
  --namespace monitoring \
  --extract-feature ingress \
  --extract-feature persistence \
  --crds-as-feature \
  --output ./packages/grafana
```

### 3. Configure features via CLI (or edit `config/*.yaml` directly)

```bash
# List generated KRM features, current state, and parameter schemas
kiln feature list ./packages/grafana

# Enable feature (validates required parameters immediately against FeatureDefinition)
kiln feature enable ./packages/grafana ingress \
  --param host=grafana.homelab.example.com \
  --param tls.enabled=true \
  --param tls.secretName=grafana-tls
```

---

## 9. Go Package Layout (`internal/importer/helm` & `internal/krmfn`)

```text
internal/
├── importer/
│   ├── importer.go            # Common Adapter interface (CLI-only)
│   └── helm/
│       ├── adapter.go         # Orchestrates Fetch -> Analyze -> Render -> Generate -> Validate -> Write
│       ├── fetcher.go         # HTTP repo + OCI puller + SHA-256 digest verifier
│       ├── analyzer.go        # values.schema.json, @param comments & Go template AST scanner
│       ├── sentinels.go       # Typed sentinel generator & dual-probe numeric tracer
│       ├── renderer.go        # Client-only Helm engine.Engine, CRD collector & determinism check
│       ├── generator.go       # AST differ -> FeatureDefinition + ApplyFeature KRM emitter (+ static crds/)
│       ├── params.go          # Dual-probe base parameter tracer -> # kpt-set: comments & config/params.yaml
│       ├── normalizer.go      # kyaml RNode sanitizer, hook wave mapper, prune policy & checksum detector
│       ├── lockfile.go        # ImportLock (local-config) serializer & managedTreeHash guard
│       └── writer.go          # KRM-identity file naming, additive params merge & Kptfile pipeline merger
└── krmfn/
    ├── registry/              # Maps OCI function URIs -> in-process Go processors
    ├── applyfeature/          # kyaml/fn/framework processor for ApplyFeature + FeatureDefinition
    ├── checksum/              # Recomputes pod template ConfigMap/Secret hash annotations
    ├── validate/              # Validates ApplyFeature configs & checks unresolved placeholders
    └── catalog/               # Native Go set-namespace, set-labels, set-annotations, search-replace, apply-replacements, apply-setters
```

### Enforcing Zero Controller Bloat

- `helm.sh/helm/v3` is imported **exclusively** inside `internal/importer/helm`.
- `cmd/kilnd` imports `internal/pipeline` and `internal/krmfn`, **never** `internal/importer`.
- `cmd/kilnd/deps_test.go` asserts via `go list -deps ./cmd/kilnd` that neither `helm.sh/helm` nor `internal/importer` is linked into the controller binary.

---

## 10. Edge Cases & Mitigations

| Edge Case | Impact if Ignored | Mitigation |
|---|---|---|
| **Complex Go template expressions (`tpl`, custom math/loops)** | Sentinel cannot represent arbitrary Turing-complete Go template code | `Analyzer` detects untranslatable expressions on a parameter path and emits a clear import warning, allowing the user to bake that value into `baseValues` or write a CEL expression in `FeatureDefinition` |
| **Coincidental constant collision (e.g., port `80` or `1`)** | Literal `1` in `revisionHistoryLimit: 1` misattributed to `replicas: 1` | Dual-probe numeric sentinels (`31801` vs `31802`): a field is bound to `${params.x}` **only** if it equals `31801` in probe A *and* `31802` in probe B |
| **Pod rollout `checksum/config` annotations** | Mutating a `ConfigMap` via KRM function fails to trigger pod rollout | `Normalizer` converts static Helm `sha256sum` annotations to dynamic tracking via `kiln-fn/pod-checksum` in `Kptfile` |
| **Helm `lookup` in templates** | Cluster-dependent output breaks hermetic Kpt guarantees | Stubbed empty in client-only `engine.Engine`; `Analyzer` flags every template invoking `lookup` |
| **`randAlphaNum` / `genSelfSignedCert`** | Secret rotation churn on every `import update` | Caught by double-render check with recommendation to use SOPS `Secret` or `cert-manager` `Certificate` |
| **Pairwise feature conflicts on same KRM path** | Enabling two features overwrites the same container arg list | `Generator` performs a combined all-features validation render and uses strategic keyed list merges (`listAppend`) rather than whole-slice replacement |

---

## 11. Testing Strategy

1. **Sentinel & Generator unit tests (`generator_test.go`, `sentinels_test.go`):**
   - Verify exact scalar binding, URL substring interpolation, dual-probe integer disambiguation, `required` guard discovery, nested boolean sub-toggles (`tls.enabled`) and reversible `true -> false -> true` toggling.
2. **Upstream `kpt fn render` parity tests:**
   - Run every generated package fixture through both `kiln render` (in-memory Go registry) and the upstream `kpt fn render` CLI (using `cmd/kiln-fn/*` container images) and assert byte-for-byte identical KRM output.
3. **Real-world chart golden tests (`testdata/charts/`):**
   - `cert-manager` (CRDs + hooks + `prometheus` & `gateway-api` features).
   - `grafana` (`ingress` with required `host` + `tls` sub-toggle, `persistence` PVC/Deployment volume swap, and `ConfigMap` rollout checksums).
   - Multi-version `kiln import update` test verifying `config/*.yaml` parameters and custom `Kptfile` mutators survive chart version upgrades untouched.
4. **Controller dependency guard (`cmd/kilnd/deps_test.go`):**
   - Fail CI if `helm.sh/helm/v3` or `internal/importer` ever enters `cmd/kilnd`'s transitive dependency tree.
