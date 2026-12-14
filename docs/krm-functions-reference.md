# Built-in KRM Functions Reference

Both `kiln` and `kilnd` execute `Kptfile` `pipeline.mutators` and `pipeline.validators` **in-process in pure Go** (`internal/krmfn/registry`) — zero containers, zero Docker-in-Docker sidecars, and sub-millisecond execution.

Image tags (`:v0.2.0`) and digests (`@sha256:...`) are stripped when resolving against the registry, and all Kpt catalog functions are registered under both:
- `ghcr.io/kptdev/krm-functions-catalog/<name>`
- `gcr.io/kpt-fn/<name>`

All package-local `functionConfig` files should include:

```yaml
metadata:
  annotations:
    config.kubernetes.io/local-config: "true"
```

so they are automatically excluded from cluster `diff`/`apply`.

---

## Summary of Registered Functions

| Function | Image URI(s) | Stage | Purpose |
|---|---|---|---|
| [`apply-feature`](#apply-feature) | `ghcr.io/magraef/kiln-fn/apply-feature` | Mutator | Feature toggles, OpenAPI/CEL param validation, resource synthesis & reversible field mutations |
| [`pod-checksum`](#pod-checksum) | `ghcr.io/magraef/kiln-fn/pod-checksum` | Mutator | Recomputes `checksum/<target>` Pod template annotations from referenced ConfigMaps/Secrets |
| [`validate-features`](#validate-features) | `ghcr.io/magraef/kiln-fn/validate-features` | Validator | Validates all `ApplyFeature` configs and fails if unresolved `${params.*}` placeholders remain |
| [`apply-setters`](#apply-setters) | `ghcr.io/kptdev/krm-functions-catalog/apply-setters`<br>`gcr.io/kpt-fn/apply-setters` | Mutator | Substitutes `# kpt-set: ...` inline scalar comments from a `ConfigMap` |
| [`apply-replacements`](#apply-replacements) | `ghcr.io/kptdev/krm-functions-catalog/apply-replacements`<br>`gcr.io/kpt-fn/apply-replacements` | Mutator | Copies fields from any source resource into selected target resource paths |
| [`set-namespace`](#set-namespace) | `ghcr.io/kptdev/krm-functions-catalog/set-namespace`<br>`gcr.io/kpt-fn/set-namespace` | Mutator | Sets namespace across namespaced resources, RBAC subjects, webhooks, CRD conversions & APIServices |
| [`set-labels`](#set-labels) | `ghcr.io/kptdev/krm-functions-catalog/set-labels`<br>`gcr.io/kpt-fn/set-labels` | Mutator | Adds or updates `metadata.labels` on all non-local resources |
| [`set-annotations`](#set-annotations) | `ghcr.io/kptdev/krm-functions-catalog/set-annotations`<br>`gcr.io/kpt-fn/set-annotations` | Mutator | Adds or updates `metadata.annotations` on all non-local resources |
| [`search-replace`](#search-replace) | `ghcr.io/kptdev/krm-functions-catalog/search-replace`<br>`gcr.io/kpt-fn/search-replace` | Mutator | Performs path/value/regex search-and-replace on scalar fields |

---

## Kiln Functions (`ghcr.io/magraef/kiln-fn/*`)

### `apply-feature`

- **Image:** `ghcr.io/magraef/kiln-fn/apply-feature:v0.1.0`
- **FunctionConfig:** `apiVersion: fn.kiln.dev/v1alpha1`, `kind: ApplyFeature`
- **Referenced Blueprint:** `apiVersion: fn.kiln.dev/v1alpha1`, `kind: FeatureDefinition` (located by `spec.definitionRef` matching `config.kubernetes.io/path`, falling back to `metadata.name`)

#### `Kptfile` Wiring

```yaml
pipeline:
  mutators:
    - name: feature-ingress
      image: ghcr.io/magraef/kiln-fn/apply-feature:v0.1.0
      configPath: config/ingress.yaml
```

#### `ApplyFeature` Schema (`config/ingress.yaml`)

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
    host: app.example.com
    tls:
      enabled: true
      secretName: app-tls
```

#### `FeatureDefinition` Schema (`functions/feature-ingress.yaml`)

- `spec.description`: Human-readable description shown in `kiln feature list`.
- `spec.schema.openAPIV3Schema`: OpenAPI v3 object schema supporting `required`, `properties` (`type`, `nullable`, `default`, `enum`, `pattern`, `format`, `items`, `additionalProperties`, nested objects/arrays), and `x-kubernetes-validations` (CEL expressions against `self`).
- `spec.resources[]`:
  - `when`: Optional CEL boolean expression against `params` (and `item`/`key`/`index` when `forEach` is set).
  - `forEach`: Optional flat collection path (e.g., `params.services` or `params.plugins`) that expands the template once per list element (`${item}`, `${item.<field>}`, `${index}`) or sorted map entry (`${key}`, `${item}`, `${item.<field>}`).
  - `template`: KRM resource template supporting `${params.<path>}` and `forEach` token interpolation. Single placeholders inside multi-element lists (e.g., `args: ["check", "api", "${params.extraArgs}"]`) splice array values inline. Synthesized resources are automatically stamped with `kiln.dev/feature: <name>` and pruned when the feature is disabled or `when` evaluates to `false`.
  - `patches[]`: Conditional mutations (`when`, `forEach`, `op`: `set` | `merge` | `listAppend` | `remove`, `path`, `value`) applied to the synthesized resource.
- `spec.mutations[]`:
  - `target`: `{ apiVersion, kind, name, namespace }` selector matching baseline non-local resources.
  - `when`, `forEach`, `op` (`set` | `merge` | `listAppend` | `remove`), `path` (supports `${params.*}` / `${item.*}` / `${key}` interpolation), `value`, `defaultValue`.
  - `op: merge` deep-merges map values into the target map without clobbering existing keys; on disable, only keys contributed by the feature are removed.
  - When `spec.enabled: false`, `defaultValue` is restored (or appended/merged items removed), making `true -> false -> true` toggling idempotent. Conditional sub-mutations (`when != ""`) never overwrite disabled baselines with enabled-state defaults, and reverts targeting containers already removed by another disabled feature no-op cleanly.
  - **Comment preservation:** Mutations preserve YAML comments (`HeadComment`, `LineComment`, `FootComment`) on the mutated resource, so downstream `# kpt-set:` directives remain intact.

#### Flat `forEach` Example (`extra/feature-ports.yaml`)

```yaml
apiVersion: fn.kiln.dev/v1alpha1
kind: FeatureDefinition
metadata:
  name: ports
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  schema:
    openAPIV3Schema:
      type: object
      properties:
        hostPorts:
          type: object
          default: {}
          additionalProperties:
            type: integer
        extraPorts:
          type: array
          default: []
          items:
            type: object
  mutations:
    - target:
        apiVersion: apps/v1
        kind: Deployment
        name: traefik
      forEach: params.hostPorts
      op: set
      path: spec.template.spec.containers[name=traefik].ports[name=${key}].hostPort
      value: ${item}
    - target:
        apiVersion: apps/v1
        kind: Deployment
        name: traefik
      forEach: params.extraPorts
      op: listAppend
      path: spec.template.spec.containers[name=traefik].ports[name=${item.name}]
      value: ${item}
```

---

### `pod-checksum`

- **Image:** `ghcr.io/magraef/kiln-fn/pod-checksum:v0.1.0`
- **FunctionConfig:** None required.

Scans live workloads (`Deployment`, `StatefulSet`, `DaemonSet`, `Job`, `CronJob`) carrying:

```yaml
metadata:
  annotations:
    kiln.dev/checksum-targets: "app-config,app-secret"
```

For each comma-separated target, Kiln computes a deterministic SHA-256 digest of matching live `ConfigMap` / `Secret` resources in the same namespace and writes `checksum/<target>: <sha256>` onto the Pod template (`spec.template.metadata.annotations`, or `spec.jobTemplate.spec.template.metadata.annotations` for `CronJob`).

---

### `validate-features`

- **Image:** `ghcr.io/magraef/kiln-fn/validate-features:v0.1.0`
- **FunctionConfig:** None required.

Runs as a `Kptfile` `pipeline.validators` step:
1. Validates every enabled `ApplyFeature` in the package against its `FeatureDefinition`'s OpenAPI v3 + CEL schema.
2. Scans all rendered non-local resources and reports an error `Result` if any unresolved `${params.*}` placeholder remains.

---

## Kpt Catalog Functions (`ghcr.io/kptdev/krm-functions-catalog/*` & `gcr.io/kpt-fn/*`)

### `apply-setters`

- **Image:** `ghcr.io/kptdev/krm-functions-catalog/apply-setters:v0.2.0` (or `gcr.io/kpt-fn/apply-setters:v0.2.0`)
- **FunctionConfig:** `v1/ConfigMap` (`configPath`) or inline `configMap:` in `Kptfile`.

```yaml
pipeline:
  mutators:
    - name: apply-params
      image: ghcr.io/kptdev/krm-functions-catalog/apply-setters:v0.2.0
      configPath: config/params.yaml
```

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: package-params
  annotations:
    config.kubernetes.io/local-config: "true"
data:
  name: cm-cluster-a
  replicas: "3"
  enableFeature: "true"
  leaderElectionNamespace: cert-manager
```

#### Behavior

- Scans all **non-local** resources recursively for scalar nodes with an inline `# kpt-set: ...` comment.
- **Single-token setter** (`# kpt-set: ${replicas}`):
  - Preserves the target YAML scalar's existing type when coercible (`!!int`, `!!float`, `!!bool`). For example, `replicas: 1 # kpt-set: ${replicas}` with `replicas: "3"` renders as integer `replicas: 3`, not string `"3"`.
- **Multi-token / interpolated setter** (`# kpt-set: ${name}-cert-manager` or `# kpt-set: --leader-election-namespace=${leaderElectionNamespace}`):
  - Substitutes all `${key}` tokens when every referenced key is present in `data`, setting the scalar tag to `!!str`.
  - If any referenced key is missing from `data`, the field is left unchanged.
- **Idempotency:** The `# kpt-set: ...` line comment is always preserved on the rendered node.
- **Skipping `local-config`:** Resources annotated with `config.kubernetes.io/local-config: "true"` are never mutated.

---

### `apply-replacements`

- **Image:** `ghcr.io/kptdev/krm-functions-catalog/apply-replacements:v0.1.1` (or `gcr.io/kpt-fn/apply-replacements:v0.1.1`)
- **FunctionConfig:** `apiVersion: fn.kpt.dev/v1alpha1`, `kind: ApplyReplacements` (`configPath`).

```yaml
apiVersion: fn.kpt.dev/v1alpha1
kind: ApplyReplacements
metadata:
  name: wire-references
  annotations:
    config.kubernetes.io/local-config: "true"
replacements:
  - source:
      kind: Secret
      name: cloudflare-api-token
      fieldPath: metadata.name            # Default: metadata.name
    targets:
      - select:
          kind: ClusterIssuer
          name: letsencrypt-prod
        fieldPaths:
          - spec.acme.solvers.0.dns01.cloudflare.apiTokenSecretRef.name

  - source:
      kind: ConfigMap
      name: package-params                # May be local-config: "true"!
      fieldPath: data.leaderElectionNamespace
    targets:
      - select:
          kind: Deployment
          name: cert-manager
        reject:
          - name: cert-manager-webhook
        fieldPaths:
          - spec.template.spec.containers.[name=cert-manager-controller].args.[--leader-election-namespace=.*]
        options:
          delimiter: "="
          index: 1
```

#### Schema Details

- **`source`**:
  - Selectors: `group`, `version`, `kind`, `name`, `namespace` (all optional; must match **exactly one** resource in the package).
  - **Can read from `local-config: "true"` resources** (such as `ConfigMap/package-params`) as well as live resources.
  - `fieldPath`: Dot-delimited path (defaults to `metadata.name`).
  - `options`: `{ delimiter, index }` — optionally splits a scalar source string by `delimiter` and extracts segment `index` (negative indices count from the end).
- **`targets[]`**:
  - `select`: `{ group, version, kind, name, namespace }`.
  - `reject[]`: Optional list of `{ group, version, kind, name, namespace }` exclusions.
  - **`local-config` safety:** Target resources annotated `config.kubernetes.io/local-config: "true"` are skipped unless `select.kind` is explicitly specified.
  - `fieldPaths[]`: One or more paths to update (defaults to `[metadata.name]`).
  - `options`:
    - `delimiter` + `index`: Replaces only the specified delimited segment of a string target (e.g., `--leader-election-namespace=kube-system` with `delimiter: "="`, `index: 1`).
    - `create: true`: Creates missing intermediate mappings and leaf scalar fields along the path.
- **Type coercion & comments:** Copying a string source (e.g., `ConfigMap.data.replicas: "3"`) onto an existing `!!int`, `!!float`, or `!!bool` scalar coerces the value cleanly and preserves existing YAML comments.

#### Supported `fieldPath` / `fieldPaths` Syntax

| Syntax | Example | Meaning |
|---|---|---|
| Dot-separated mapping keys | `spec.template.spec.serviceAccountName` | Walks nested YAML mappings |
| Escaped dots in key names | `metadata.annotations.cert-manager\.io/inject-ca-from` | Matches literal key `cert-manager.io/inject-ca-from` |
| Bracketed/quoted map keys | `metadata.annotations["cert-manager.io/inject-ca-from"]` | Matches literal key containing `.` or `/` |
| Numeric sequence index | `spec.acme.solvers.0.dns01` or `containers[0]` or `args[-1]` | Selects sequence element (negative counts from end) |
| Sequence wildcard | `webhooks.*.clientConfig.service.namespace` or `containers[*].image` | Matches all elements in a sequence |
| Keyed mapping selector | `containers.[name=controller].image` or `containers[name=controller].image` | Matches mapping element(s) in a sequence where `key == value` |
| Regex scalar selector | `args.[--leader-election-namespace=.*]` | Matches scalar sequence element(s) matching the regex |

---

### `set-namespace`

- **Image:** `ghcr.io/kptdev/krm-functions-catalog/set-namespace:v0.4.1` (or `gcr.io/kpt-fn/set-namespace:v0.4.1`)
- **FunctionConfig:** `ConfigMap` (`data.namespace`), inline `configMap: { namespace: <ns> }`, or `kind: SetNamespace` (`metadata.name`).

```yaml
pipeline:
  mutators:
    - name: set-namespace
      image: ghcr.io/kptdev/krm-functions-catalog/set-namespace:v0.4.1
      configMap:
        namespace: cert-manager-prod
```

#### Behavior

- Renames `Namespace` resources (`metadata.name`) to the target namespace.
- Sets `metadata.namespace` on all namespaced live resources (skips `local-config` and cluster-scoped kinds such as `ClusterRole`, `ClusterRoleBinding`, `CustomResourceDefinition`, `ValidatingWebhookConfiguration`, `MutatingWebhookConfiguration`, `APIService`, `StorageClass`, `IngressClass`, etc.).
- Updates cross-resource namespace references automatically:
  - `RoleBinding` / `ClusterRoleBinding`: `subjects[].namespace` (when present)
  - `ValidatingWebhookConfiguration` / `MutatingWebhookConfiguration`: `webhooks[].clientConfig.service.namespace` (when present)
  - `CustomResourceDefinition`: `spec.conversion.webhook.clientConfig.service.namespace` (when present)
  - `APIService`: `spec.service.namespace` (when present)

---

### `set-labels`

- **Image:** `ghcr.io/kptdev/krm-functions-catalog/set-labels:v0.2.0` (or `gcr.io/kpt-fn/set-labels:v0.2.0`)
- **FunctionConfig:** `ConfigMap` (`data`) or inline `configMap:`.

```yaml
pipeline:
  mutators:
    - name: set-labels
      image: ghcr.io/kptdev/krm-functions-catalog/set-labels:v0.2.0
      configMap:
        app.kubernetes.io/part-of: platform
        env: production
```

Merges all key/value pairs into `metadata.labels` of every non-local resource (preserving existing labels not present in `functionConfig`).

---

### `set-annotations`

- **Image:** `ghcr.io/kptdev/krm-functions-catalog/set-annotations:v0.1.4` (or `gcr.io/kpt-fn/set-annotations:v0.1.4`)
- **FunctionConfig:** `ConfigMap` (`data`) or inline `configMap:`.

```yaml
pipeline:
  mutators:
    - name: set-annotations
      image: ghcr.io/kptdev/krm-functions-catalog/set-annotations:v0.1.4
      configMap:
        owner: platform-team
```

Merges all key/value pairs into `metadata.annotations` of every non-local resource.

---

### `search-replace`

- **Image:** `ghcr.io/kptdev/krm-functions-catalog/search-replace:v0.2.0` (or `gcr.io/kpt-fn/search-replace:v0.2.0`)
- **FunctionConfig:** `ConfigMap` (`data`) or inline `configMap:`.

Supported keys:
- `by-value`: Exact scalar value to match.
- `by-value-regex`: Go regular expression matched against scalar values (supports capture groups like `$1` in `put-value`).
- `by-path`: Optional dot-delimited field path filter (e.g., `spec.template.spec.containers.image`).
- `put-value`: Replacement string (if omitted, function is a no-op).

```yaml
pipeline:
  mutators:
    - name: rewrite-registry
      image: ghcr.io/kptdev/krm-functions-catalog/search-replace:v0.2.0
      configMap:
        by-value-regex: '^quay\.io/jetstack/(.*)$'
        put-value: 'registry.internal.example.com/jetstack/$1'
```

Skips all `local-config: "true"` resources.

---

## Custom User KRM Functions (WASI / `wazero`)

Need custom mutation or validation logic beyond the built-in functions above? Kiln executes custom `wasm32-wasip1` KRM functions in-process via pure-Go `wazero` with full sandboxing and OCI distribution (`kiln fn init|build|push`, `--wasm-map`, and `FunctionSource` CRDs). See [Writing & Running Custom KRM Functions](custom-functions.md).
