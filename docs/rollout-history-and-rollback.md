# Rollout History & Rollback

Kiln provides lightweight, zero-storage rollout history and per-deployment rollback across the controller (`kilnd`), the CLI (`kiln rollout`), and the embedded web UI.

Instead of introducing an external database, mutating shared `PackageSource` objects, or suspending reconciliation during an incident, Kiln stores the last **3** successful rollouts (configurable up to 10) directly in `PackageDeployment.status.history` and performs rollbacks by pinning a single deployment via `PackageDeployment.spec.pinnedRevision`.

---

## Table of Contents

1. [Design Principles & Lifecycle](#1-design-principles--lifecycle)
2. [How Rollout History Works](#2-how-rollout-history-works)
   - [Captured Revision Metadata (Git & OCI)](#21-captured-revision-metadata-git--oci)
   - [History Recording & Deduplication](#22-history-recording--deduplication)
   - [Configuring Retention (`spec.revisionHistoryLimit`)](#23-configuring-retention-specrevisionhistorylimit)
3. [How Rollback & Pinning Work](#3-how-rollback--pinning-work)
   - [Per-Deployment Isolation & Active Drift Healing](#31-per-deployment-isolation--active-drift-healing)
   - [Artifact Resolution (Cache Fast Path & On-Demand Fallback)](#32-artifact-resolution-cache-fast-path--on-demand-fallback)
   - [Resuming Latest](#33-resuming-latest)
4. [CLI Reference (`kiln rollout`)](#4-cli-reference-kiln-rollout)
   - [Inspect History (`kiln rollout history`)](#41-inspect-history-kiln-rollout-history)
   - [Rollback (`kiln rollout undo`)](#42-rollback-kiln-rollout-undo)
   - [Resume Tracking Latest (`kiln rollout resume`)](#43-resume-tracking-latest-kiln-rollout-resume)
5. [Embedded Web UI Workflow](#5-embedded-web-ui-workflow)
6. [CRD Schema Reference](#6-crd-schema-reference)
7. [Operational & GitOps Considerations](#7-operational--gitops-considerations)

---

## 1. Design Principles & Lifecycle

Rollback in a GitOps engine needs to balance **fast incident recovery** with **clear declarative state**:

1. **No extra storage or database:** Rollout history lives in `PackageDeployment.status.history` and is strictly bounded (default `3`, hard cap `10`) so Kubernetes objects stay tiny in etcd.
2. **Per-deployment blast radius:** Multiple `PackageDeployment` resources often share a single `PackageSource` (for example, a monorepo). Pinning lives on `PackageDeployment.spec.pinnedRevision`, so rolling back one application never holds back any other deployment sharing the same source.
3. **Drift healing stays on:** Unlike `spec.suspend: true`, a pinned deployment continues reconciling on its normal interval against the pinned revision, protecting against manual cluster drift while the rollback is active.
4. **Survives cache eviction and controller restarts:** `kilnd` reuses cached artifacts when present, and falls back to fetching the exact Git commit or immutable OCI digest on demand if the local cache was evicted or the pod restarted.
5. **Explicit exit from rollback:** A pinned deployment intentionally ignores newer upstream revisions until an operator runs `kiln rollout resume` (or clicks **Resume Latest** in the UI) — or removes `spec.pinnedRevision`.

```mermaid
flowchart LR
    Source["PackageSource\n(tracks branch / tag head)"] -->|Normal tracking| PD["PackageDeployment"]
    PD -->|"1. Successful reconcile"| History["status.history\n(last N known-good rollouts)"]
    History -->|"2. kiln rollout undo\nor UI Rollback"| Pin["spec.pinnedRevision\n{revision, digest}"]
    Pin -->|"3. Fast path: local ArtifactStore\nSlow path: Git commit / OCI @digest"| Reconcile["Reconcile & heal drift\nat pinned revision"]
    Pin -->|"4. kiln rollout resume\nor UI Resume Latest"| Unpin["spec.pinnedRevision: null"]
    Unpin -->|"Tracks head again"| Source
```

---

## 2. How Rollout History Works

### 2.1 Captured Revision Metadata (Git & OCI)

When `PackageSourceReconciler` fetches a new revision, it populates human-readable metadata on `PackageSource.status.artifact`:

| Source Type | `artifact.message` | `artifact.author` |
|---|---|---|
| **Git** | First line of the commit message (truncated to 120 characters) | Commit author name |
| **OCI** | `org.opencontainers.image.description` (falls back to `org.opencontainers.image.title`, truncated to 120 characters) | `org.opencontainers.image.authors` (truncated to 80 characters) |

When `PackageDeploymentReconciler` successfully applies and health-checks an artifact, it copies that metadata into `PackageDeployment.status.history`.

### 2.2 History Recording & Deduplication

History entries are ordered **newest first** (index `#1` is the most recently deployed successful revision):

- **Only successful rollouts are recorded:** Failed validations, failed SSA applies, or unhealthy rollouts update `status.lastAttemptedRevision` and `Ready=False`, leaving `status.history` untouched so known-good revisions are never overwritten by broken deployments.
- **Periodic re-syncs are deduplicated:** If the top entry (`history[0]`) already matches the reconciled `revision` and `digest`, Kiln keeps the list intact instead of pushing out older rollouts during routine drift checks. (If `message` or `author` was previously empty, it is backfilled.)
- **Re-deploying an earlier revision moves it to the top:** Rolling back to `#2` (or re-applying a previous revision) promotes that entry to `#1` with a fresh `deployedAt` timestamp without creating duplicate entries for the same `revision` + `digest`.

### 2.3 Configuring Retention (`spec.revisionHistoryLimit`)

By default, each `PackageDeployment` keeps its last **3** successful rollouts. You can tune this per deployment with `spec.revisionHistoryLimit`:

- **Default:** `3` (when omitted)
- **Maximum:** `10` (values above `10` are clamped to `10` to keep CRD status compact)
- **Disable history:** set `revisionHistoryLimit: 0` (clears `status.history`)

```yaml
apiVersion: kiln.dev/v1alpha1
kind: PackageDeployment
metadata:
  name: payments-api
  namespace: kiln-system
spec:
  sourceRef:
    name: platform-repo
  path: ./packages/payments-api
  revisionHistoryLimit: 5
```

---

## 3. How Rollback & Pinning Work

### 3.1 Per-Deployment Isolation & Active Drift Healing

Triggering a rollback sets `spec.pinnedRevision` and bumps the `kiln.dev/reconcile-requested-at` annotation on the target `PackageDeployment`:

```yaml
metadata:
  annotations:
    kiln.dev/reconcile-requested-at: "2026-12-12T09:15:00Z"
spec:
  pinnedRevision:
    revision: main@3a8f1c90e4b2...
    digest: sha256:9f2b...
```

While `spec.pinnedRevision` is set:

- `PackageSource` continues polling upstream normally, and all other `PackageDeployment` objects referencing the same source continue tracking the latest revision.
- The pinned `PackageDeployment` reconciles strictly against `spec.pinnedRevision`, ignoring newer commits or OCI tags published to `PackageSource`.
- Scheduled interval reconciliations still run and heal drift against the pinned revision.
- Live diffs in the web UI compare the cluster against `spec.pinnedRevision.digest` rather than `PackageSource.status.artifact.digest`.

### 3.2 Artifact Resolution (Cache Fast Path & On-Demand Fallback)

When `PackageDeploymentReconciler` resolves a pinned revision (`resolveTargetArtifact`):

1. **Metadata lookup:** Reuses `message`, `author`, and `digest` from `status.history` (or `src.Status.Artifact` if it matches) when available.
2. **Cache fast path:** If `pinnedRevision.digest` is present in `kilnd`'s bounded local `ArtifactStore`, Kiln loads the tarball directly with zero network calls.
3. **On-demand slow path:** If the artifact was evicted from the local cache or `kilnd` restarted:
   - **Git sources:** Extracts the commit SHA from `pinnedRevision.revision` (for example `main@<sha>` → `<sha>`), fetches that exact commit using the source's credentials and `sparsePath`, and stores the tarball in `ArtifactStore`.
   - **OCI sources:** Pulls by immutable digest (`<url>@sha256:...`) whenever a `sha256:` digest is known (falling back to `<url>:<revision>` if only a tag was supplied), and caches the pulled artifact.

### 3.3 Resuming Latest

Resuming clears `spec.pinnedRevision` (`null`) and bumps `kiln.dev/reconcile-requested-at`. On the immediate reconciliation that follows, the controller reads `PackageSource.status.artifact` again and converges the cluster back to the latest upstream revision.

---

## 4. CLI Reference (`kiln rollout`)

All `kiln rollout` subcommands accept `-n, --namespace` (defaults to `default`), `--kubeconfig`, and `--context`.

### 4.1 Inspect History (`kiln rollout history`)

Lists recorded successful rollouts from `PackageDeployment.status.history` and marks the currently active or pinned revision:

```bash
kiln rollout history payments-api -n kiln-system
```

Example output:

```text
PackageDeployment: kiln-system/payments-api
#  REVISION          STATUS  DEPLOYED              AUTHOR       MESSAGE
1  main@9c41f2e0a81  active  2026-12-12T08:40:12Z  Alice Meyer  Upgrade payments-api to v2.4.0
2  main@7b10d8e3f44          2026-12-11T16:22:05Z  Bob Patel    Tune HPA target CPU to 70%
3  main@2a9e5c1b077          2026-12-10T11:05:31Z  Alice Meyer  Add readiness probe timeout
```

For scripting or CI inspection, request JSON output:

```bash
kiln rollout history payments-api -n kiln-system -o json
```

### 4.2 Rollback (`kiln rollout undo`)

Pins the `PackageDeployment` to a previous successful revision from `status.history` and requests an immediate reconciliation:

```bash
# Smart default rollback + wait for Ready
kiln rollout undo payments-api -n kiln-system --wait

# Roll back by 1-based history index (either "2" or "#2")
kiln rollout undo payments-api -n kiln-system --to 2 --wait

# Roll back by revision SHA prefix, full revision, or digest prefix
kiln rollout undo payments-api -n kiln-system --to 7b10d8e --wait --timeout 3m
```

#### Smart Default Target Selection (when `--to` is omitted)

`kiln rollout undo` inspects deployment health before choosing a target:

| Current Deployment State | Default Rollback Target | Why |
|---|---|---|
| **Latest rollout failed** (`Ready != True` and `lastAttemptedRevision != history[0].revision`) | `history[0]` (`#1`) | The broken revision was never added to `status.history`, so `#1` is the last known-good rollout. |
| **Deployment is healthy** (or currently running `history[0]`) | First entry in `status.history` whose revision differs from the active/pinned revision (typically `#2`) | Steps back to the previous successful release. |

#### `--to` Selector Matching

When `--to <selector>` is provided, Kiln resolves it in order:

1. **1-based history index:** `2` or `#2` selects `status.history[1]`.
2. **Exact match:** exact `revision` or `digest` match in `status.history`.
3. **Unique prefix match:** prefix of `revision`, `digest`, or the commit SHA segment after `@` (for example `7b10d8e` matches `main@7b10d8e3f44...`). Ambiguous prefixes fail safely and ask for a longer prefix or index.

### 4.3 Resume Tracking Latest (`kiln rollout resume`)

Clears `spec.pinnedRevision` and triggers reconciliation back to the head of `PackageSource`:

```bash
kiln rollout resume payments-api -n kiln-system --wait
```

If the deployment is not currently pinned, `kiln rollout resume` exits cleanly without modifying the resource.

---

## 5. Embedded Web UI Workflow

When `kilnd` is running with the embedded UI enabled (default `--ui-addr :8081`), rollout history and rollback are available directly in the browser:

- **Deployments overview (`/`):** Pinned deployments display a **Pinned · `<rev>`** badge on their card so operators can immediately spot deployments that are not tracking latest.
- **Deployment detail header (`/deployments/{namespace}/{name}`):** Displays a **Pinned** badge and a warning banner explaining that upstream updates are paused for this deployment, alongside a **Resume Latest** button.
- **History tab (`/deployments/{namespace}/{name}?tab=history`):** Shows all recorded entries in `status.history` with revision, commit/OCI message, author, deploy timestamp, active/pinned badge, and a per-entry **Rollback** button (with an `hx-confirm` confirmation dialog).

### UI Safeguards

- **History-only rollback target:** `POST /actions/deployments/{namespace}/{name}/rollback` only accepts revisions that exist in `PackageDeployment.status.history`, preventing arbitrary revision injection from the UI.
- **CSRF & read-only enforcement:** Rollback (`POST .../rollback`) and resume (`POST .../resume-latest`) routes enforce Kiln's same-origin + HTMX (`HX-Request` / `Sec-Fetch-Site`) middleware and are automatically disabled when `kilnd` is started with `--ui-read-only`.

---

## 6. CRD Schema Reference

Fields added to `PackageDeployment` (`kiln.dev/v1alpha1`) and `PackageSource` (`kiln.dev/v1alpha1`):

```yaml
# PackageDeployment
spec:
  revisionHistoryLimit: 3          # Optional integer (0..10), default 3
  pinnedRevision:                  # Optional; set to pin, omit/null to track source head
    revision: main@7b10d8e3f44...  # Required when pinnedRevision is set
    digest: sha256:...             # Optional artifact digest for local cache / OCI pull

status:
  lastAttemptedRevision: main@9c41f2e0a81...
  lastAppliedRevision: main@7b10d8e3f44...
  history:
    - revision: main@7b10d8e3f44...
      digest: sha256:...
      message: "Tune HPA target CPU to 70%"
      author: "Bob Patel"
      deployedAt: "2026-12-11T16:22:05Z"
```

```yaml
# PackageSource
status:
  artifact:
    revision: main@9c41f2e0a81...
    digest: sha256:...
    message: "Upgrade payments-api to v2.4.0"
    author: "Alice Meyer"
    lastUpdateTime: "2026-12-12T08:40:00Z"
    size: 48120
```

---

## 7. Operational & GitOps Considerations

- **Temporary mitigation vs. permanent Git revert:** Pinning via `kiln rollout undo` or the UI is ideal for rapid incident mitigation (restoring service in seconds without waiting for a PR/CI pipeline). Once the incident is stabilized, revert the bad commit in Git (or publish a fixed OCI release) and run `kiln rollout resume` so the deployment tracks upstream again.
- **App-of-Apps compatibility:** If a parent `PackageDeployment` reconciles child `PackageDeployment` YAML manifests via Server-Side Apply, omit `spec.pinnedRevision` from the child manifest in Git. Because Kiln's rollback patch uses merge-patch ownership on `spec.pinnedRevision`, a parent SSA apply that does not declare `pinnedRevision` will not clobber an active pin. (Conversely, declaring `pinnedRevision` explicitly in Git lets you manage pins declaratively.)
- **Upstream reachability after cache eviction:** If `kilnd` restarts or evicts older tarballs from its local cache while a deployment is pinned, the pinned Git commit must still exist in the remote repository (avoid force-pushing/rewriting deployed history) and the pinned OCI digest must still exist in the registry (avoid aggressive tag/digest garbage collection within your rollback window).
- **Scope of rollback:** Rolling back re-renders and re-applies the older package artifact using the deployment's current `spec.configOverrides`, pruning resources introduced only by newer revisions (unless marked `kiln.dev/prune: disabled`). External stateful side effects — such as irreversible database schema migrations — must still be handled at the application level.
