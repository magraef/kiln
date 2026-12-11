# Multi-Cluster Reuse, Composition & Parameter Propagation

This guide explains how to use a **single Kiln Kpt package** across multiple clusters with different feature toggles and parameters, extend imported Helm packages with custom Kubernetes resources (such as `ClusterIssuer`s and SOPS-encrypted `Secret`s), compose packages with Kpt subpackages, and propagate parameters using both `apply-setters` (`# kpt-set:`) and `apply-replacements` — all while keeping `kiln import update` completely safe.

All examples below use the real `oci://quay.io/jetstack/charts/cert-manager` chart.

---

## Table of Contents

1. [Import Once with Features & Base Parameters](#1-import-once-with-features--base-parameters)
2. [Reuse One Package Across Multiple Clusters](#2-reuse-one-package-across-multiple-clusters)
   - [Via `kilnd` GitOps (`PackageDeployment.spec.configOverrides`)](#21-via-kilnd-gitops-packagedeploymentspecconfigoverrides)
   - [Via CLI / CI (`--override-file`, `--set-feature`, `--set-param`)](#22-via-cli--ci---override-file---set-feature---set-param)
3. [Add Extra Resources & Secrets Safely (`extra/`, `secrets/`)](#3-add-extra-resources--secrets-safely-extra-secrets)
   - [Automatic Wave `10` Ordering for CustomResources](#31-automatic-wave-10-ordering-for-customresources)
   - [Pre-Pipeline & Post-Pipeline SOPS Decryption](#32-pre-pipeline--post-pipeline-sops-decryption)
4. [Parameter Propagation: `apply-setters` vs `apply-replacements` vs `ApplyFeature`](#4-parameter-propagation-apply-setters-vs-apply-replacements-vs-applyfeature)
   - [Choosing the Right Mechanism](#41-choosing-the-right-mechanism)
   - [Using `apply-setters` (`# kpt-set:`)](#42-using-apply-setters--kpt-set)
   - [Using `apply-replacements`](#43-using-apply-replacements)
   - [Combining All Three in One Package](#44-combining-all-three-in-one-package)
5. [Composing Packages with Kpt Subpackages](#5-composing-packages-with-kpt-subpackages)
6. [Safe Upstream Upgrades (`kiln import update`)](#6-safe-upstream-upgrades-kiln-import-update)

---

## 1. Import Once with Features & Base Parameters

Import `cert-manager` once into a shared Kpt package directory, extracting:

- All discovered boolean chart features automatically (`--auto-features=true` is the default — including `crds`, `cainjector`, `prometheus`, `startupapicheck`, etc.).
- Helm's `Release.Name` as a reusable `${name}` setter (`--extract-name`).
- Specific scalar Helm values as reusable setters (`--extract-param <paramName>:<helmPath>`).

```bash
kiln import helm \
  --chart oci://quay.io/jetstack/charts/cert-manager \
  --namespace cert-manager \
  --extract-name \
  --extract-param replicas:replicaCount \
  --extract-param leaderElectionNamespace:global.leaderElection.namespace \
  --output ./packages/cert-manager
```

> [!TIP]
> For charts that ship CRDs in a static `crds/` directory (rather than behind a `crds.enabled` template toggle like `cert-manager`), pass **`--crds-as-feature`**. Kiln wraps those static CRDs into `functions/feature-crds.yaml` and `config/crds.yaml` (`enabled: true` by default) so you can toggle them per cluster in the exact same way.

### What Gets Generated

```text
packages/cert-manager/
├── Kptfile                        # Pipeline: feature-* mutators -> apply-params -> validate-features
├── import-lock.yaml               # Provenance, managedFiles, managedMutators & managedTreeHash
├── resources/                     # Importer-owned base manifests (with # kpt-set: comments)
│   ├── deployment-cert-manager.yaml
│   ├── deployment-cert-manager-webhook.yaml
│   ├── kube-system/
│   │   ├── role-cert-manager-leaderelection.yaml
│   │   └── rolebinding-cert-manager-leaderelection.yaml
│   └── ...
├── config/                        # User-owned local-config inputs
│   ├── crds.yaml                  # ApplyFeature (enabled: false by default in cert-manager)
│   ├── cainjector.yaml            # ApplyFeature (enabled: true)
│   ├── prometheus.yaml            # ApplyFeature (enabled: true)
│   ├── params.yaml                # ConfigMap/package-params (name, replicas, leaderElectionNamespace)
│   └── ...
└── functions/                     # Importer-owned FeatureDefinition blueprints
    ├── feature-crds.yaml          # Includes kiln.dev/prune: disabled (from helm.sh/resource-policy: keep)
    └── ...
```

Inside `resources/deployment-cert-manager.yaml`, Kiln automatically annotated every field traced from `--extract-name` and `--extract-param` using standard Kpt `# kpt-set:` comments:

```yaml
metadata:
  name: cert-manager-cert-manager # kpt-set: ${name}-cert-manager
  labels:
    app.kubernetes.io/instance: cert-manager # kpt-set: ${name}
spec:
  replicas: 1 # kpt-set: ${replicas}
  template:
    spec:
      serviceAccountName: cert-manager-cert-manager # kpt-set: ${name}-cert-manager
      containers:
        - name: cert-manager-controller
          args:
            - --leader-election-namespace=kube-system # kpt-set: --leader-election-namespace=${leaderElectionNamespace}
```

And `config/params.yaml` holds the chart defaults (marked `config.kubernetes.io/local-config: "true"`):

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: package-params
  annotations:
    config.kubernetes.io/local-config: "true"
data:
  leaderElectionNamespace: kube-system
  name: cert-manager
  replicas: "1"
```

---

## 2. Reuse One Package Across Multiple Clusters

With a single package in Git or OCI (`packages/cert-manager`), you can deploy:

- **Cluster A:** Install CRDs (`crds.enabled: true`), run 3 controller replicas, release prefix `cm-a`.
- **Cluster B:** Skip CRDs (`crds.enabled: false`, e.g., CRDs managed centrally), run 1 replica, release prefix `cm-b`, store leader-election leases in `cert-manager`.

Overrides are applied **in memory** before the `Kptfile` pipeline runs — you never fork or duplicate `packages/cert-manager`.

### 2.1 Via `kilnd` GitOps (`PackageDeployment.spec.configOverrides`)

Each cluster defines its own `PackageDeployment` pointing at the same `PackageSource` and `path`:

**`clusters/cluster-a/cert-manager.yaml`**

```yaml
apiVersion: kiln.dev/v1alpha1
kind: PackageDeployment
metadata:
  name: cert-manager
  namespace: kiln-system
spec:
  sourceRef:
    name: platform-packages
  path: ./packages/cert-manager
  targetNamespace: cert-manager
  interval: 5m
  prune: true
  wait: true
  decryption:
    provider: sops
    secretRef:
      name: sops-age
  configOverrides:
    - kind: ApplyFeature
      name: crds
      patch:
        spec:
          enabled: true
          params:
            keep: true
    - kind: ConfigMap
      name: package-params
      patch:
        data:
          name: cm-a
          replicas: "3"
```

**`clusters/cluster-b/cert-manager.yaml`**

```yaml
apiVersion: kiln.dev/v1alpha1
kind: PackageDeployment
metadata:
  name: cert-manager
  namespace: kiln-system
spec:
  sourceRef:
    name: platform-packages
  path: ./packages/cert-manager
  targetNamespace: cert-manager
  interval: 5m
  prune: true
  wait: true
  decryption:
    provider: sops
    secretRef:
      name: sops-age
  configOverrides:
    - kind: ApplyFeature
      name: crds
      patch:
        spec:
          enabled: false
    - kind: ConfigMap
      name: package-params
      patch:
        data:
          name: cm-b
          leaderElectionNamespace: cert-manager
```

> [!NOTE]
> `configOverrides[]` entries support `kind` (required), `name` (required), `patch` (required deep-merge map), plus optional `apiVersion` and `namespace` to disambiguate targets when multiple resources share a `Kind`/`Name`. An override fails closed if it matches zero resources in the package tree.

### 2.2 Via CLI / CI (`--override-file`, `--set-feature`, `--set-param`)

The exact same overrides work locally and in CI on `kiln render`, `kiln validate`, `kiln diff`, and `kiln apply`:

#### Option 1: Pass the `PackageDeployment` manifest directly via `--override-file`

`--override-file` accepts any of:
- A `PackageDeployment` manifest (Kiln extracts `spec.configOverrides` automatically).
- A YAML list of `ConfigOverride` objects.
- Single or multi-document (`---`) `ConfigOverride` objects.

```bash
# Render & validate Cluster A using the exact same GitOps PackageDeployment YAML
kiln validate ./packages/cert-manager --override-file ./clusters/cluster-a/cert-manager.yaml
kiln render   ./packages/cert-manager --override-file ./clusters/cluster-a/cert-manager.yaml

# Diff & apply Cluster B from CI
kiln diff  ./packages/cert-manager -n cert-manager --override-file ./clusters/cluster-b/cert-manager.yaml --exit-code
kiln apply ./packages/cert-manager -n cert-manager --override-file ./clusters/cluster-b/cert-manager.yaml --prune --wait
```

#### Option 2: Ad-hoc overrides with `--set-feature` and `--set-param`

```bash
# Cluster A
kiln render ./packages/cert-manager \
  --set-feature crds.enabled=true \
  --set-param name=cm-a \
  --set-param replicas=3

# Cluster B (shorthand feature flag + explicit leader election namespace)
kiln diff ./packages/cert-manager -n cert-manager \
  --set-feature crds=false \
  --set-param name=cm-b \
  --set-param leaderElectionNamespace=cert-manager
```

`--set-param` target formats:
- `<key>=<value>` — patches `ConfigMap/package-params` (`data.<key>`).
- `<name>:<key>=<value>` — patches `ConfigMap/<name>` (`data.<key>`).
- `<Kind>/<Name>:<key>=<value>` — patches `ApplyFeature/<Name>` (`spec.params.<key>` with nested dot-path and YAML scalar type parsing) or `<Kind>/<Name>` (`data.<key>` for `ConfigMap`/`Secret`).

When both `--override-file` and `--set-feature` / `--set-param` are supplied, `--override-file` entries are applied first and inline CLI flags take precedence on top.

---

## 3. Add Extra Resources & Secrets Safely (`extra/`, `secrets/`)

Never edit files inside `resources/` or `functions/feature-*.yaml` directly — those are owned by the Helm importer and guarded by `managedTreeHash`.

Instead, put your own Kubernetes manifests, custom KRM `functionConfig`s, and SOPS-encrypted secrets into dedicated user-owned directories such as **`extra/`** and **`secrets/`**:

```text
packages/cert-manager/
├── Kptfile
├── import-lock.yaml
├── resources/                    # Importer-managed (regenerated on update)
├── functions/                    # Importer-managed (regenerated on update)
├── config/                       # User-managed feature toggles & params.yaml
├── extra/                        # User-managed extra resources & custom functionConfigs
│   ├── clusterissuer.yaml
│   └── replacements.yaml
└── secrets/                      # User-managed SOPS-encrypted Secrets
    └── cloudflare-api-token.enc.yaml
```

For example, add a Cloudflare DNS-01 Secret (`secrets/cloudflare-api-token.enc.yaml`, encrypted with `sops --encrypt --in-place --age <pubkey> --encrypted-regex '^(data|stringData)$'`) and a `ClusterIssuer` (`extra/clusterissuer.yaml`):

**`packages/cert-manager/extra/clusterissuer.yaml`**

```yaml
apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata:
  name: letsencrypt-prod
spec:
  acme:
    email: ops@example.com # kpt-set: ${acmeEmail}
    server: https://acme-v02.api.letsencrypt.org/directory
    privateKeySecretRef:
      name: letsencrypt-prod-account-key
    solvers:
      - dns01:
          cloudflare:
            apiTokenSecretRef:
              name: placeholder-secret
              key: api-token
```

### 3.1 Automatic Wave `10` Ordering for CustomResources

Bundling a `ClusterIssuer` (`cert-manager.io/v1`) inside the same package as `cert-manager` works out of the box without manual wave annotations:

| Wave | Resources | Behavior |
|---|---|---|
| `-10` | `CustomResourceDefinition` | Applied first; Kiln waits for `Established=True` and refreshes the RESTMapper |
| `-8` | `Namespace` | Created before namespaced objects |
| `-5` | Pre-install / pre-upgrade hooks | Translated from Helm hooks |
| `0` | Workloads (`Deployment`, `Service`, `Secret`, `ValidatingWebhookConfiguration`, RBAC, etc.) | Applied and waited on (`kstatus`) until controllers and webhooks are healthy |
| `5` | Post-install / post-upgrade hooks | Translated from Helm hooks (e.g., `cert-manager-startupapicheck`) |
| `10` | **Package-defined CustomResources** | Any resource whose API group matches a CRD in the package (`spec.group`, e.g., `cert-manager.io`) automatically defaults to wave `10` — applied only **after** CRDs, controllers, webhooks, and startup checks are ready |

Every resource's resolved wave is also stored in the package inventory (`PackageDeployment.status.inventory` / `kiln-inv-<pkg>`), so **pruning and deletion run in reverse wave order**: wave `10` `ClusterIssuer`s are deleted cleanly while the controller/CRDs are still up, before wave `0` workloads and (if enabled) wave `-10` CRDs.

You can always override a specific resource's wave with `metadata.annotations["kiln.dev/apply-wave"]`.

### 3.2 Pre-Pipeline & Post-Pipeline SOPS Decryption

Kiln supports SOPS + `age` encryption in **two** places, both strictly ephemeral in memory (never written to disk, byte buffers zeroed after use):

1. **Pre-pipeline (encrypted `local-config` inputs):** If you encrypt a `local-config: "true"` file (for example, an `ApplyFeature` or `ConfigMap/package-params` containing sensitive values), Kiln decrypts it in memory **before** `Kptfile` mutators run during `kiln diff`, `kiln apply`, `kiln render --decrypt`, and `kilnd` reconciliation.
2. **Post-pipeline (encrypted Kubernetes `Secret`s):** SOPS-encrypted `Secret` manifests in `secrets/*.enc.yaml` are decrypted in memory right before live SSA diff/apply (and redacted as `<redacted:sha256:...>` in `kiln diff` output).

Default `kiln render <pkg-dir>` (without `--decrypt`) **never** decrypts either kind, ensuring accidental leaks to stdout or Git are impossible.

---

## 4. Parameter Propagation: `apply-setters` vs `apply-replacements` vs `ApplyFeature`

Kiln supports **all three** Kpt-native parameterization mechanisms in-process (zero containers).

### 4.1 Choosing the Right Mechanism

| Mechanism | How It Works | Best Used For |
|---|---|---|
| **`ApplyFeature`** (`ghcr.io/magraef/kiln-fn/apply-feature`) | Toggles entire resource groups on/off, validates OpenAPI v3 + CEL rules, applies conditional patches & reversible mutations | Feature switches (`crds`, `ingress`, `prometheus`, `persistence`) that add/remove resources or require schema/CEL validation |
| **`apply-setters`** (`ghcr.io/kptdev/krm-functions-catalog/apply-setters`) | Scans YAML inline `# kpt-set: ${var}` comments and substitutes values from a `ConfigMap` | Helm-style scalar placeholders propagated across many fields/substrings (`${name}`, `${replicas}`, `${leaderElectionNamespace}`, `${acmeEmail}`); generated automatically by `--extract-name` & `--extract-param` |
| **`apply-replacements`** (`ghcr.io/kptdev/krm-functions-catalog/apply-replacements`) | Copies a field from any source resource (live resource or `local-config` `ConfigMap`) into selected target resource paths via `ApplyReplacements` | Cross-resource wiring (`Secret.metadata.name` → `ClusterIssuer` secretRef, `Service.metadata.name` → `Ingress`), or propagating values into resources that do **not** have `# kpt-set:` comments |

### 4.2 Using `apply-setters` (`# kpt-set:`)

1. Add values to `config/params.yaml` (or any `local-config` `ConfigMap`):
   ```yaml
   apiVersion: v1
   kind: ConfigMap
   metadata:
     name: package-params
     annotations:
       config.kubernetes.io/local-config: "true"
   data:
     acmeEmail: ops@example.com
     name: cert-manager
     replicas: "1"
   ```
2. Place `# kpt-set:` comments on target scalars (single-token setters preserve `!!int`, `!!float`, and `!!bool` YAML types; multi-token setters interpolate substrings):
   ```yaml
   spec:
     replicas: 1 # kpt-set: ${replicas}
     acme:
       email: ops@example.com # kpt-set: ${acmeEmail}
   ```
3. Wire `apply-setters` into `Kptfile`:
   ```yaml
   - name: apply-params
     image: ghcr.io/kptdev/krm-functions-catalog/apply-setters:v0.2.0
     configPath: config/params.yaml
   ```

The `# kpt-set:` comment is preserved after substitution, so rendering is 100% idempotent.

### 4.3 Using `apply-replacements`

`apply-replacements` lets you keep references in sync without editing comments inside upstream manifests. For example, wire `Secret/cloudflare-api-token`'s `metadata.name` directly into `ClusterIssuer/letsencrypt-prod`:

**`packages/cert-manager/extra/replacements.yaml`**

```yaml
apiVersion: fn.kpt.dev/v1alpha1
kind: ApplyReplacements
metadata:
  name: wire-issuer-secret
  annotations:
    config.kubernetes.io/local-config: "true"
replacements:
  - source:
      kind: Secret
      name: cloudflare-api-token
      fieldPath: metadata.name
    targets:
      - select:
          kind: ClusterIssuer
          name: letsencrypt-prod
        fieldPaths:
          - spec.acme.solvers.0.dns01.cloudflare.apiTokenSecretRef.name
```

You can also read from a `local-config` `ConfigMap` (such as `config/params.yaml`) and push values into any target field — including delimiter-split substrings (like `--flag=value`) or regex-matched args (`[--leader-election-namespace=.*]`). See the [Built-in KRM Functions Reference](krm-functions-reference.md#apply-replacements) for full selector syntax.

### 4.4 Combining All Three in One Package

In `packages/cert-manager/Kptfile`, order your mutators cleanly:

```yaml
apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: cert-manager
pipeline:
  mutators:
    # Importer-managed block (tracked by import-lock.yaml integrity.managedMutators)
    - name: feature-cainjector
      image: ghcr.io/magraef/kiln-fn/apply-feature:v0.1.0
      configPath: config/cainjector.yaml
    - name: feature-crds
      image: ghcr.io/magraef/kiln-fn/apply-feature:v0.1.0
      configPath: config/crds.yaml
    - name: apply-params
      image: ghcr.io/kptdev/krm-functions-catalog/apply-setters:v0.2.0
      configPath: config/params.yaml
    # User-authored mutators placed after the managed block (preserved across updates!)
    - name: wire-issuer-secret
      image: ghcr.io/kptdev/krm-functions-catalog/apply-replacements:v0.1.1
      configPath: extra/replacements.yaml
  validators:
    - name: validate-features
      image: ghcr.io/magraef/kiln-fn/validate-features:v0.1.0
```

> [!TIP]
> Because `apply-feature` preserves YAML comments across mutations, `apply-params` safely runs **after** `feature-*` mutators (so feature target selectors still match base resource names before `${name}` substitution). User mutators placed before or after the managed block retain their exact relative position on `kiln import update`.

---

## 5. Composing Packages with Kpt Subpackages

If you prefer **strict physical separation** between an unmodified upstream Helm import and your organization's additions (`ClusterIssuer`, `Secret`, `set-namespace`, `set-labels`, `apply-replacements`), use **Kpt subpackages**!

Any subdirectory containing its own `Kptfile` is automatically loaded by Kiln as a subpackage:

```text
packages/cert-manager-stack/
├── Kptfile                        # Parent wrapper pipeline (runs after upstream/)
├── extra/
│   ├── clusterissuer.yaml
│   └── replacements.yaml
├── secrets/
│   └── cloudflare-api-token.enc.yaml
└── upstream/                      # Unmodified `kiln import helm` output!
    ├── Kptfile
    ├── import-lock.yaml
    ├── resources/
    ├── config/
    └── functions/
```

### How Kiln Executes Subpackages

1. **Tree-wide overrides:** `configOverrides` (from `PackageDeployment` or CLI `--override-file` / `--set-feature` / `--set-param`) are applied across the entire package tree before execution. Use optional `subpath: upstream` on a `ConfigOverride` if two packages in the tree share an identical `Kind`/`Name`.
2. **Depth-first (bottom-up) pipeline execution:** Kiln runs `upstream/Kptfile` first, strips `upstream`'s `local-config` objects, prefixes rendered resource paths with `upstream/`, and bubbles the live resources up into the parent `cert-manager-stack` package.
3. **Parent pipeline runs over the combined resources:** The parent `Kptfile` runs its own mutators and validators (`apply-replacements`, `set-labels`, `set-namespace`, etc.) across both the bubbled `upstream` resources and the parent's `extra/` + `secrets/` manifests!
4. **Zero-friction upstream upgrades:** Upgrading `cert-manager` is simply:
   ```bash
   kiln import update ./packages/cert-manager-stack/upstream --version v1.22.0
   kiln validate ./packages/cert-manager-stack
   ```

---

## 6. Safe Upstream Upgrades (`kiln import update`)

When a new upstream Helm chart version is published, run:

```bash
# 1. Dry-run: regenerates in memory and runs the FULL Kptfile pipeline against your
#    preserved config/, extra/, secrets/, and custom Kptfile mutators without touching disk.
kiln import update ./packages/cert-manager --version v1.22.0 --dry-run

# 2. Apply the update
kiln import update ./packages/cert-manager --version v1.22.0
```

### What `kiln import update` Guarantees

- **Exact file ownership (`integrity.managedFiles`):** Only files previously generated by the importer are deleted and regenerated. Anything you placed in `extra/`, `secrets/`, or custom `functions/` is never deleted or overwritten.
- **Tamper detection (`integrity.managedTreeHash`):** If someone accidentally edited a file inside `resources/`, `kiln import update` refuses to clobber it unless `--force` is passed (and reminds you to place custom resources in `extra/` or `secrets/`).
- **Additive `config/params.yaml` merge:** Your customized values in `config/params.yaml` are preserved verbatim; any newly extracted upstream parameters are appended with their chart defaults.
- **Exact `Kptfile` mutator ownership (`integrity.managedMutators`):** Only mutators tracked in `managedMutators` are replaced — user-authored mutators (even if named `feature-*`!) and validators are preserved in their exact relative order (before vs after the managed block).
- **End-to-end post-update pipeline validation:** Both `--dry-run` and normal updates validate the merged package through the full `pipeline.Runner` so breaking upstream renames or newly required feature parameters are caught immediately.

---

## Next Steps

- [Built-in KRM Functions Reference](krm-functions-reference.md) — full schema & selector reference for `apply-setters`, `apply-replacements`, `set-namespace`, `apply-feature`, and more
- [Getting Started Guide](getting-started.md) — installation, SOPS setup, CLI `diff`/`apply`, and `kilnd` GitOps
- [Helm-to-Package & KRM Function Generator](helm-importer.md) — internal design of sentinel tracing and `ImportLock`
