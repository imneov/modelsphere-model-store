AGENT_BIN     := bin/model-store-agent
APISERVER_BIN := bin/model-stored
AGENT_IMAGE   ?= ghcr.io/modelsphere/model-store-agent:dev
API_IMAGE     ?= ghcr.io/modelsphere/model-stored:dev

.PHONY: build test vet helm-lint plugin-build plugin-package docker-build clean

build:
	go build -o $(AGENT_BIN) ./cmd/model-store-agent
	go build -o $(APISERVER_BIN) ./cmd/model-stored

test:
	go test -race -v ./...

vet:
	go vet ./...

helm-lint:
	helm lint deploy/helm/model-store
	helm lint --strict console-plugin

plugin-build:
	cd console-plugin && npm run typecheck && npm run build

plugin-package:
	cd console-plugin && npm run package

docker-build:
	docker build -t $(AGENT_IMAGE) -f Dockerfile .
	docker build -t $(API_IMAGE) -f Dockerfile.apiserver .

clean:
	rm -rf bin/ console-plugin/dist/ console-plugin/frontend/
