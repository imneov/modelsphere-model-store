# model-store

Node-level model weight discovery, completeness verification, Kubernetes Node labeling, and label-triggered model downloading for **ModelSphere**.

## What It Does

- **Phase 1 — Local Model Discovery & Scheduling Labels**
  - Runs as a DaemonSet (`model-store-agent`) on GPU nodes and mounts user-configured `modelDirs` (e.g. `/data/model` or `/mnt/disk0/models`).
  - Watches directory changes (`fsnotify` + periodic reconciliation) and verifies model completeness via metadata & shard indices (`model.safetensors.index.json`, `pytorch_model.bin.index.json`, `*.gguf`, `.model-ready`, temporary file & write-stability checks) without slow full-weight hashing.
  - Patches this node's Kubernetes labels under `model.modelsphere.dev/<key>=ready|incomplete` so `swiss` and `kube-scheduler` can schedule pods strictly onto nodes holding complete weights.
  - Reports detailed inventory (path, size, format, disk free space, progress, errors) into a per-node `NodeModel` CR owned by the `Node` (`OwnerReference -> Node`, no finalizers), so Kubernetes GC automatically cleans up the CR when a node is deleted.

- **Phase 2 — Label-Triggered Downloads & Explicit Cleanup**
  - Watches this node's `model.modelsphere.dev/*` labels:
    - Set `model.modelsphere.dev/<key>=pending` to download a model onto the node.
    - Resolves the source from `ModelSource` CR → ConfigMap `sources` → ModelSphere `model-catalog`.
    - Downloads via `ms://` (ModelScope), `hf://` (HuggingFace), `stage://` (shared storage copy), or `s3://` into **`<targetModelDir>/.staging/<relPath>`** (strictly on the same mounted disk as the user's configured model directory) and atomically renames to `<targetModelDir>/<relPath>` after passing completeness verification.
    - Removing a `ready` label never deletes weights on disk; deleting weights requires explicitly setting `model.modelsphere.dev/<key>=deleting`.

## Label State Machine

| Label Value | Meaning |
|---|---|
| `pending` | Requested for download onto this node |
| `downloading` | Downloading into `<modelDir>/.staging/<relPath>` |
| `ready` | Complete weights on disk (used by deployment `nodeAffinity`) |
| `incomplete` | Directory exists but weights are incomplete or still being copied |
| `failed` | Download failed (see `NodeModel.status.models[].message`) |
| `deleting` | Explicit request to delete weights from disk |

## Quick Start

```bash
# Install CRDs + DaemonSet
helm upgrade --install model-store ./deploy/helm/model-store \
  -n modelsphere-system --create-namespace \
  --set config.modelDirs[0]=/data/model

# Check discovered model labels on nodes
kubectl get nodes --show-labels | grep model.modelsphere.dev

# Inspect per-node inventory and free disk space
kubectl get nodemodels

# Trigger a download onto gpu-node-01 (when source is in ModelSource CR, config, or catalog)
kubectl label node gpu-node-01 model.modelsphere.dev/qwen32=pending
```

See [docs/design.md](docs/design.md) for full architecture and `swiss` integration details.
