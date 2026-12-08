BINARY := bin/model-store-agent
IMAGE  ?= ghcr.io/modelsphere/model-store-agent:dev

.PHONY: build test vet helm-lint docker-build clean

build:
	go build -o $(BINARY) ./cmd/model-store-agent

test:
	go test -race -v ./...

vet:
	go vet ./...

helm-lint:
	helm lint deploy/helm/model-store

docker-build:
	docker build -t $(IMAGE) .

clean:
	rm -rf bin/
