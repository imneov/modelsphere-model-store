# Model Store

Model Store manages model weight files on Kubernetes GPU nodes for
[ModelSphere](https://github.com/modelsphere/modelsphere). A **node agent**
watches each node's configured model directories, verifies weight completeness
without hashing hundreds of gigabytes of tensors, and records file readiness in
a per-node **`NodeModel`** resource. **`ModelTask`** resources track downloads,
verification, and deletion independently of scheduling eligibility.
Schedulers and [Swiss](https://github.com/modelsphere/swiss) use those labels to
place inference workloads only on nodes that already hold complete weights.
The agent publishes a `ready` Node label when complete files also have scheduling
demand. Downloads use staging on the same mounted model disk and promote
atomically after verification.

## Features

- **Automatic local discovery.** Scans configured `modelDirs` (via `fsnotify`
  and periodic reconciliation) without pre-registering manually copied weights.
- **Fast metadata completeness checks.** Verifies `config.json` with
  `model.safetensors.index.json` / `pytorch_model.bin.index.json` shard lists,
  standalone `.safetensors` / `.gguf` files, temporary download suffixes, write
  stability windows, or an explicit `.model-ready` marker.
- **Scheduling-ready Node labels.** Publishes deterministic
  `model.modelsphere.dev/<key>=ready` labels for complete, eligible files using
  the shared [`pkg/labelkey`](pkg/labelkey/labelkey.go) encoding so deployment
  `nodeAffinity` and autoscaled replicas always land on nodes with complete
  weights. File state and task progress remain available even without a label.
- **Same-disk staging and atomic promotion.** Downloads write to
  `<modelDir>/.staging/<relPath>` (along with `HF_HOME` / `MODELSCOPE_CACHE`) on
  the user's configured model mount and
  promote via same-filesystem `os.Rename` after passing completeness checks.
- **Pluggable fetchers.** Supports `ms://` (ModelScope), `hf://` (HuggingFace),
  `stage://` (shared NFS/Lustre to local NVMe), and `s3://`, with disk space
  preflight, per-model file locks, cancellation, and restart recovery.
- **Leak-free Kubernetes lifecycle.** Each `NodeModel` CR carries an
  `OwnerReference` pointing to its `Node` with no finalizers: deleting a node
  garbage-collects its `NodeModel` automatically. Losing demand withdraws the
  scheduling label without deleting files; managed deletion is an explicit task.
- **Console plugin.** Ships the **模型文件** remote plugin for
  [ModelSphere Console](https://github.com/modelsphere/console) backed by
  `model-stored`, with node filtering, ModelScope/HuggingFace search, README
  preview, download progress, explicit deletion, and one-click deploy handoff.

## Architecture

```text
Console UI (model-files plugin)
        │  /oapis/model-store.modelsphere.dev/v1alpha1/*
        ▼
  model-stored (Deployment) ──► ModelSource + ModelTask + NodeModel registration/demand
                                           │
                                           ▼
  model-store-agent (DaemonSet on GPU nodes)
    ├── DiskWatcher + CompletenessChecker ──► Publish eligible ready Node labels
    │                                     ──► Upsert own NodeModel CR (OwnerRef -> Node)
    └── ModelTask watcher + Downloader    ──► <modelDir>/.staging/<relPath> ──► atomic rename
```

Details: [design document](docs/design.md).

## Install

### 1. Deploy the node agent and CRDs

```bash
helm install model-store ./deploy/helm/model-store \
  -n modelsphere-system --create-namespace \
  --set config.modelDirs[0]=/data/model
```

Helm installs CRDs on a fresh install but does not upgrade files in `crds/`.
For an existing release, apply all three CRDs before upgrading the agent:

```bash
kubectl apply -f deploy/helm/model-store/crds/
helm upgrade model-store ./deploy/helm/model-store \
  -n modelsphere-system --reuse-values
```

Use an image built from the same version of the code as the CRDs. The Console
API service account also needs access to `modeltasks`; upgrade its chart when
upgrading the API. Inventory discovery alone does not publish scheduling labels:

```bash
kubectl get nodemodels
kubectl get modeltasks
```

### 2. Download and request prewarming

Choose an existing node running the agent with `/data/model` mounted. Once its
`NodeModel` exists, define a source and create a download task:

```bash
MODEL_NODE=gpu-node-01
kubectl get nodemodel "$MODEL_NODE"
kubectl apply -f examples/modelsource-qwen32.yaml
kubectl create -f - <<EOF
apiVersion: model.modelsphere.dev/v1alpha1
kind: ModelTask
metadata:
  generateName: qwen32-download-
spec:
  nodeName: ${MODEL_NODE}
  modelKey: qwen32
  type: download
  path: /data/model/qwen32
  sourceRef: qwen32
EOF
kubectl patch nodemodel "$MODEL_NODE" --type merge \
  -p '{"spec":{"demands":{"qwen32":{"prewarmRequested":true}}}}'
kubectl get modeltasks
kubectl get node "$MODEL_NODE" -o jsonpath='{.metadata.labels.model\.modelsphere\.dev/qwen32}'
```

The task records `pending`, `running`, `verifying`, then a terminal result. The
Node label appears only after file readiness and demand are both satisfied.
Release this prewarm request without altering service references or deleting files:

```bash
kubectl patch nodemodel "$MODEL_NODE" --type merge \
  -p '{"spec":{"demands":{"qwen32":{"prewarmRequested":false}}}}'
```

For custom sources, `sourceRef` is the exact `ModelSource.metadata.name` and
does not fall back if missing. Its resolved `targetDir` must be a configured
`modelDir`, `targetSubdir` must encode to `modelKey`, and their joined path must
equal the task's `path`. Omit `sourceRef` to use CR/config/catalog resolution.
Private sources can use `spec.authSecretRef`; the relevant download CLI must be
installed in the agent image. `stage://` sources must be mounted into the agent.

### 3. Install the Console plugin (optional)

Build and package the Console **模型文件** plugin and `model-stored` chart:

```bash
cd console-plugin
npm install
npm run package
helm upgrade --install model-files ./dist/console-model-files-0.1.0.tgz \
  -n console-system --create-namespace
```

To preview the UI locally with mock data (requires a sibling `../console` checkout):

```bash
cd console-plugin
npm run preview
```

## Concepts

| | |
|---|---|
| **Node label** | `model.modelsphere.dev/<key>=ready` indicates complete files with scheduling demand. Legacy action labels are still accepted for compatibility. |
| **`NodeModel`** | Cluster-scoped per-node inventory. `status.models[].file` records file state; `.scheduling` records eligibility and grace deadline. `spec.registeredPaths` and `spec.demands` record registrations and demand. Owned by `Node`. |
| **`ModelTask`** | Cluster-scoped download/verify/delete operation for one node, model key, and absolute path. Status holds progress, errors, and timestamps; retry creates a new task linked by `retryOf`. |
| **`ModelSource`** | Cluster-scoped static mapping from a model key to a source URI (`ms://`, `hf://`, `stage://`, `s3://`), optional revision, target `modelDir`, and auth Secret. Decoupled from node lifecycle. |
| **Staging directory** | `<modelDir>/.staging/<relPath>` inside the user's configured model directory so temporary files share the model disk and promote atomically. |
| **`model-store-agent`** | DaemonSet running on GPU nodes that owns disk discovery, completeness verification, downloading, and patching its own `Node` and `NodeModel`. |
| **`model-stored`** | HTTP API backing the Console plugin: reads inventory, proxies hub metadata, writes sources, registrations, demand, and tasks. |

`NodeModel.spec.demands[<key>]` makes complete files eligible when
`serviceReferences > 0`, `deploymentPlanned`, `prewarmRequested`, or
`wakeOnDemand` is set. Service/deployment integrations must write their own
demand fields; these flags do not themselves download files or start services.
`evict: true` withdraws eligibility without deleting files. The API prewarm
operation changes only `prewarmRequested`.

Set `config.labelGracePeriod` (for example `5m`) to retain a previously eligible
ready label briefly after the last demand disappears. The default `0s` removes
it on the next reconciliation; positive deadlines are recorded in
`status.models[].scheduling.graceUntil` and checked during reconciliation.
Incomplete files, eviction, and deletion do not receive this grace period.

Legacy `pending`/`downloading`/`deleting` action labels and legacy status fields
remain supported for existing clients. New operations use tasks; removing a
`ready` label never deletes weights. Registered paths that are not visible
through a direct mount or `hostRootPath` are reported as `unknown`, not ready.

## HTTP API

The Console endpoints use `/api/v1`. Creating a model file records a `ModelSource`
for downloads or a per-node local registration, then creates a `ModelTask` of type
`download` or `verify`. Managed disk deletion creates a `delete` task and requests
cancellation of conflicting work. External paths are only unregistered.
No HTTP operation writes action labels; only the agent publishes verified files
when scheduling demand makes them eligible.

| Method | Path | Result |
|---|---|---|
| `GET` | `/model-files` | Existing flattened rows plus `file`, `eligible`, and latest `task` |
| `POST` | `/model-files` | Register/download; optional `prewarm: true` requests publication |
| `DELETE` | `/model-files/{node}/{key}?deleteDisk=true` | Queue managed deletion; otherwise unregister |
| `POST` | `/model-files/{node}/{key}/verify` | Queue verification of the recorded path |
| `POST` / `DELETE` | `/model-files/{node}/{key}/prewarm` | Request/release prewarming without changing other demand |
| `GET` | `/model-tasks?node=…&key=…` | Task history, including completed and cancelled operations |
| `POST` | `/model-tasks/{name}/cancel` | Set `spec.cancelRequested` |
| `POST` | `/model-tasks/{name}/retry` | Create a new task with `retryOf`, preserving the original result |

An identical active operation is reused. A conflicting operation returns `409`;
deletion can supersede existing work. Unverified registrations and legacy labels
do not establish file readiness. Removing a registration or requesting deletion
also releases its prewarm request.

## Repository layout

```text
api/v1alpha1/          NodeModel, ModelSource, ModelTask types and GVR/GVK definitions
pkg/labelkey/          Deterministic model-path -> Kubernetes label key encoder (shared with swiss)
internal/
  config/              ConfigMap YAML loader and safety validation
  scanner/             Multi-root directory scanner, fsnotify watcher, completeness checker
  resolver/            ModelSource CR -> ConfigMap -> model-catalog resolution chain
  downloader/          Bounded worker, file locks, same-disk .staging, ms/hf/stage/s3 fetchers
  reconciler/          Node label JSON-Patch reconciler, NodeModel CR sync, restart recovery
  apiserver/           HTTP API and upstream hub proxy for model-stored
  agent/               DaemonSet wiring and /healthz /readyz /status server
cmd/
  model-store-agent/   DaemonSet entrypoint
  model-stored/        Console plugin API server entrypoint
console-plugin/        ModelSphere Console remote plugin (React + @modelsphere/ui + Helm chart)
deploy/helm/           Helm chart and CRDs for model-store-agent
docs/                  Architecture and design documentation
examples/              Sample ModelSource and Pod nodeAffinity manifests
```

## Documentation

- [Design](docs/design.md): state machine, completeness heuristics, staging
  guarantees, CR lifecycle, and Swiss integration
- [Examples](examples/): sample `ModelSource` CRs and `nodeAffinity` snippets

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md): `go vet ./...` and `go test -race ./...`
at the root, `npm run typecheck && npm run build` in `console-plugin/`, and
`helm lint` on both charts.

## License

[Apache License 2.0](LICENSE).
