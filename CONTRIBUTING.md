# Contributing to Model Store

## Development setup

Requirements:

- Go 1.26+
- Node.js 22+ and npm (for `console-plugin/`, with a sibling `../console` checkout for `@modelsphere/plugin-sdk` and `@modelsphere/ui`)
- Helm 3.15+

## Running checks

```bash
# Go backend (agent + apiserver + shared labelkey)
go vet ./...
go test -race ./...

# Agent Helm chart
helm lint deploy/helm/model-store

# Console plugin frontend + chart
cd console-plugin
npm ci
npm run typecheck
npm run build
helm lint --strict .
```

## Commit messages

Use concise, imperative subjects describing the change:

```text
feat(scanner): verify pytorch_model.bin.index.json shards
fix(downloader): keep HF_HOME inside target modelDir staging cache
docs: document ModelSource authSecretRef fields
```

## Pull requests

- Keep `pkg/labelkey` deterministic and backward-compatible—both `model-store-agent` and `swiss` rely on identical key derivation.
- Never write download temporary files or caches outside the user's configured `modelDirs`.
- Never attach finalizers to `NodeModel` CRs; rely on `OwnerReference` to `Node` for cleanup.
