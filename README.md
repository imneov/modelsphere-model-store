# Model Store

Model Store manages model weight files on Kubernetes GPU nodes for
[ModelSphere](https://github.com/modelsphere/modelsphere). A **node agent**
watches each node's configured model directories, verifies weight completeness
without hashing hundreds of gigabytes of tensors, and publishes the result as
Kubernetes **Node labels** and a per-node **`NodeModel`** status resource.
Schedulers and [Swiss](https://github.com/modelsphere/swiss) use those labels to
place inference workloads only on nodes that already hold complete weights.
Setting a node label to `pending` triggers an on-node download into a staging
directory on the same mounted model disk and promotes it atomically when ready.

## Features

- **Automatic local discovery.** Scans configured `modelDirs` (via `fsnotify`
  and periodic reconciliation) without pre-registering manually copied weights.
- **Fast metadata completeness checks.** Verifies `config.json` with
  `model.safetensors.index.json` / `pytorch_model.bin.index.json` shard lists,
  standalone `.safetensors` / `.gguf` files, temporary download suffixes, write
  stability windows, or an explicit `.model-ready` marker.
- **Scheduling-ready Node labels.** Publishes deterministic
  `model.modelsphere.dev/<key>=ready|incomplete|downloading|failed` labels using
  the shared [`pkg/labelkey`](pkg/labelkey/labelkey.go) encoding so deployment
  `nodeAffinity` and autoscaled replicas always land on nodes with complete
  weights.
- **Same-disk staging and atomic promotion.** Downloads write to
  `<modelDir>/.staging/<relPath>` (along with `HF_HOME` / `MODELSCOPE_CACHE`) on
  the user's configured model mount—never filling the container rootfs—and
  promote via same-filesystem `os.Rename` after passing completeness checks.
- **Pluggable fetchers.** Supports `ms://` (ModelScope), `hf://` (HuggingFace),
  `stage://` (shared NFS/Lustre to local NVMe), and `s3://`, with disk space
  preflight, per-model file locks, cancellation, and restart recovery.
- **Leak-free Kubernetes lifecycle.** Each `NodeModel` CR carries an
  `OwnerReference` pointing to its `Node` with no finalizers: deleting a node
  garbage-collects its `NodeModel` automatically, deleting files on disk removes
  the corresponding label, and deleting a `ready` label never deletes weights on
  disk unless explicitly marked `deleting`.
- **Console plugin.** Ships the **模型文件** remote plugin for
  [ModelSphere Console](https://github.com/modelsphere/console) backed by
  `model-stored`, with node filtering, ModelScope/HuggingFace search, README
  preview, download progress, explicit deletion, and one-click deploy handoff.

## Architecture

```text
Console UI (model-files plugin)
        │  /oapis/model-store.modelsphere.dev/v1alpha1/*
        ▼
  model-stored (Deployment) ──► ModelSource CR + Node label (=pending / =deleting)
                                           │
                                           ▼
  model-store-agent (DaemonSet on GPU nodes)
    ├── DiskWatcher + CompletenessChecker ──► Patch own Node labels (model.modelsphere.dev/<key>)
    │                                     ──► Upsert own NodeModel CR (OwnerRef -> Node)
    └── NodeLabelWatcher + Downloader     ──► <modelDir>/.staging/<relPath> ──► atomic rename
```

Details: [design document](docs/design.md).

## Install

### 1. Deploy the node agent and CRDs

```bash
helm upgrade --install model-store ./deploy/helm/model-store \
  -n modelsphere-system --create-namespace \
  --set config.modelDirs[0]=/data/model
```

Verify discovered model labels and per-node inventory:

```bash
kubectl get nodes --show-labels | grep model.modelsphere.dev
kubectl get nodemodels
```

### 2. Trigger a download via Node label

Define a `ModelSource` (or rely on `model-catalog` / ConfigMap `sources`), then
label the target node:

```bash
kubectl apply -f examples/modelsource-qwen32.yaml
kubectl label node gpu-node-01 model.modelsphere.dev/qwen32=pending
```

Once complete, the label transitions `pending` → `downloading` → `ready`.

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
| **Node label** | `model.modelsphere.dev/<key>=<state>` on each Kubernetes `Node`. `ready` is matched by deployment `nodeAffinity`; `pending` triggers a download; `deleting` explicitly removes files on disk. |
| **`NodeModel`** | Cluster-scoped observed projection per node (disk capacity, free space, model list, size, progress, errors). Owned by `Node` so Kubernetes GC cleans it up when a node is removed. |
| **`ModelSource`** | Cluster-scoped static mapping from a model key to a source URI (`ms://`, `hf://`, `stage://`, `s3://`), optional revision, target `modelDir`, and auth Secret. Decoupled from node lifecycle. |
| **Staging directory** | `<modelDir>/.staging/<relPath>` inside the user's configured model directory so temporary files share the model disk and promote atomically. |
| **`model-store-agent`** | DaemonSet running on GPU nodes that owns disk discovery, completeness verification, downloading, and patching its own `Node` and `NodeModel`. |
| **`model-stored`** | Stateless HTTP API server backing the Console plugin (lists `NodeModel`s, proxies ModelScope/HuggingFace search & READMEs, writes `ModelSource` + Node labels). |

## Repository layout

```text
api/v1alpha1/          NodeModel and ModelSource Go types and GVR/GVK definitions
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
