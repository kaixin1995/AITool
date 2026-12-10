# syntax=docker/dockerfile:1.7
# AI-Tool Go 插件化网关多阶段、多架构（linux/amd64, linux/arm64）Dockerfile。
#
# 单架构构建：
#   docker build -t aitool:latest .
# 多架构构建：
#   docker buildx build --platform linux/amd64,linux/arm64 -t aitool:latest .
# 极简网关版构建：
#   docker build --build-arg BUILD_FLAVOR=minimal -t aitool:minimal .

ARG NODE_IMAGE=node:22-alpine
ARG GO_IMAGE=golang:1.27-alpine
ARG ALPINE_IMAGE=alpine:3.21

# ── Stage 1: 构建 Vue 3 管理后台 SPA ───────────────────────────────────────────
FROM --platform=$BUILDPLATFORM ${NODE_IMAGE} AS frontend-builder

WORKDIR /src/frontend
COPY frontend/package.json frontend/package-lock.json ./
RUN npm ci

COPY frontend/ ./
RUN mkdir -p /src/go/wwwroot && npm run build

# ── Stage 2: 零 CGO 交叉编译内嵌前端的单静态二进制 ─────────────────────────────
FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS go-builder

ENV GOTOOLCHAIN=auto \
    CGO_ENABLED=0

WORKDIR /src/go
COPY go/go.mod go/go.sum ./
RUN go mod download

COPY go/ ./
COPY --from=frontend-builder /src/go/wwwroot/ ./internal/web/embedded_wwwroot/

ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=""
ARG BUILD_FLAVOR="full"
ARG INCLUDE_WASM="0"

RUN set -eu; \
    VER="${VERSION}"; \
    if [ -z "${VER}" ]; then \
        VER=$(sed -n 's/.*Version[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' internal/config/version.go | head -n 1); \
    fi; \
    VER="${VER:-2.0.0}"; \
    BUILD_TIME=$(date -u +%Y-%m-%dT%H:%M:%SZ); \
    TAGS="embed_frontend"; \
    if [ "${BUILD_FLAVOR}" = "minimal" ] || [ "${BUILD_FLAVOR}" = "minimal_gateway" ]; then \
        TAGS="${TAGS},minimal_gateway"; \
    fi; \
    if [ "${INCLUDE_WASM}" = "1" ] || [ "${INCLUDE_WASM}" = "true" ]; then \
        TAGS="${TAGS},wasm_plugins"; \
    fi; \
    LDFLAGS="-s -w -X github.com/kaixin1995/AITool/go/internal/config.Version=${VER} -X github.com/kaixin1995/AITool/go/internal/config.BuildTime=${BUILD_TIME}"; \
    mkdir -p /out; \
    GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" go build -trimpath -tags "${TAGS}" -ldflags "${LDFLAGS}" -o /out/aitool-server ./cmd/aitool-server; \
    GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" go build -trimpath -ldflags "${LDFLAGS}" -o /out/aitool-migrate ./cmd/aitool-migrate

# ── Stage 3: 精简运行镜像（含 CA 根证书与时区表） ──────────────────────────────
FROM ${ALPINE_IMAGE}

RUN apk add --no-cache ca-certificates tzdata \
    && mkdir -p /app /data /data/logs /data/plugins /data/sql-migrations

COPY --from=go-builder /out/aitool-server /app/aitool-server
COPY --from=go-builder /out/aitool-migrate /app/aitool-migrate

ENV TZ=Asia/Shanghai \
    AI_TOOL_DATA_DIR=/data \
    GOMEMLIMIT=96MiB \
    GOGC=100

WORKDIR /data
VOLUME ["/data"]
EXPOSE 15029

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD sh -c 'wget -qO- "http://127.0.0.1:${Server__Port:-15029}/health" >/dev/null || exit 1'

ENTRYPOINT ["/app/aitool-server"]
CMD ["--data-dir", "/data"]
