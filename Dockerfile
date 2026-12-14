# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS builder
WORKDIR /src
ARG GOPROXY=https://goproxy.cn,direct
ARG GOSUMDB=sum.golang.google.cn
ENV GOPROXY=${GOPROXY} GOSUMDB=${GOSUMDB}

COPY go.mod go.sum ./
RUN go mod download

COPY . .
ARG TARGETOS=linux
ARG TARGETARCH=amd64
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/model-store-agent ./cmd/model-store-agent

# Runtime image: includes Python CLIs (modelscope + huggingface_hub) for Phase 2 downloads.
# Pass --build-arg INSTALL_DOWNLOAD_CLIS=false for a minimal Phase-1-only / stage:// image.
FROM python:3.12-slim-bookworm
ARG INSTALL_DOWNLOAD_CLIS=true

RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates \
      rsync \
    && rm -rf /var/lib/apt/lists/* \
    && if [ "$INSTALL_DOWNLOAD_CLIS" = "true" ]; then \
         pip install --no-cache-dir huggingface_hub modelscope; \
       fi

COPY --from=builder /out/model-store-agent /usr/local/bin/model-store-agent

EXPOSE 8081
ENTRYPOINT ["/usr/local/bin/model-store-agent"]
