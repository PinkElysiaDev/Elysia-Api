# Production single-image deployment (frontend is embedded into the Go binary).
# Standard hardened run (add ELYSIA_API_MASTER_KEY only when using an external key):
# docker run -d --name elysia-api --restart unless-stopped --init --read-only --tmpfs /tmp:size=64m,mode=1777 --security-opt no-new-privileges:true --cap-drop ALL -p "${ELYSIA_BIND_ADDRESS:-127.0.0.1}:${ELYSIA_HTTP_PORT:-8765}:8765" -v elysia-data:/data -e ELYSIA_API_HOST=0.0.0.0 [-e ELYSIA_API_MASTER_KEY] elysia-api:local

FROM --platform=$BUILDPLATFORM node:22-bookworm-slim AS frontend-builder
WORKDIR /workspace
COPY package.json package-lock.json ./
COPY packages/webui/package.json packages/webui/package.json
# The lockfile pins transitive dependencies; installing without it would drift.
RUN npm ci --no-audit --no-fund
# 前端构建的 prebuild 校验依赖 scripts/login-trace（verify.mjs 及其标注文件）。
COPY scripts/ scripts/
COPY packages/webui/ packages/webui/
RUN npm run build --workspace @root/webui

# 源码快照阶段：elysia code 的 embed 源是构建产物，与 WebUI 资产一样必须在镜像内
# 重新生成（仓库里只跟踪 _snapshot/README.md 占位）。scripts/source-snapshot.mjs
# 以 scripts/source-snapshot.json 清单为权威：无 .git 时跳过过期校验，只要求清单中
# 列出的每个文件都存在于该阶段（backend 源码、webui src、docs 当前指南）。
FROM --platform=$BUILDPLATFORM node:22-bookworm-slim AS snapshot-builder
WORKDIR /workspace
COPY scripts/source-snapshot.mjs scripts/source-snapshot.json scripts/
COPY backend/ backend/
COPY packages/webui/src/ packages/webui/src/
COPY docs/ docs/
# 与 scripts/build-standalone.mjs 的快照同步步骤一致：保留 README 占位，按清单写入 gzip 源。
RUN node --input-type=module -e " \
  const { existsSync, readFileSync, rmSync, mkdirSync, writeFileSync } = await import('node:fs'); \
  const { join } = await import('node:path'); \
  const { copySnapshotPlan, readSnapshotPlan } = await import('./scripts/source-snapshot.mjs'); \
  const root = process.cwd(); \
  const snapshotRoot = join(root, 'backend', 'server', '_snapshot'); \
  const keepPath = join(snapshotRoot, 'README.md'); \
  const keep = existsSync(keepPath) ? readFileSync(keepPath, 'utf8') : ''; \
  const plan = readSnapshotPlan(root); \
  rmSync(snapshotRoot, { recursive: true, force: true }); \
  mkdirSync(snapshotRoot, { recursive: true }); \
  copySnapshotPlan(plan, snapshotRoot); \
  if (keep) writeFileSync(keepPath, keep) \
  "

FROM --platform=$BUILDPLATFORM golang:1.27.2-bookworm AS backend-builder
WORKDIR /workspace/backend
COPY backend/go.mod backend/go.sum ./
RUN go mod download
COPY backend/ ./
COPY --from=snapshot-builder /workspace/backend/server/_snapshot/ ./server/_snapshot/
COPY --from=frontend-builder /workspace/packages/webui/dist ./webui/dist
ARG TARGETOS
ARG TARGETARCH
# 版本标识经 ldflags 注入 /health 上报；版本未传时为 dev，提交未传时为空。
ARG APP_VERSION=dev
ARG APP_COMMIT
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -trimpath -ldflags="-s -w -X github.com/elysia-api/backend/server.AppVersion=${APP_VERSION} -X github.com/elysia-api/backend/server.AppCommit=${APP_COMMIT}" -o /out/elysia-api .

FROM alpine:3.22
RUN apk add --no-cache ca-certificates \
    && addgroup -S -g 65532 elysia \
    && adduser -S -D -H -u 65532 -G elysia elysia \
    && mkdir -p /data \
    && chown 65532:65532 /data \
    && printf '%s\n' \
       '#!/bin/sh' \
       'set -eu' \
       '/usr/local/bin/elysia-api "$@" &' \
       'pid=$!' \
       'shutdown_requested=0' \
       'shutdown() {' \
       '  shutdown_requested=1' \
       '  wget -q -T 2 -O /dev/null --post-data="" http://127.0.0.1:8765/__shutdown || kill -TERM "$pid" 2>/dev/null || true' \
       '}' \
       'trap shutdown TERM INT' \
       'status=0' \
       'while true; do' \
       '  if wait "$pid"; then' \
       '    status=0' \
       '    break' \
       '  fi' \
       '  status=$?' \
       '  if [ "$shutdown_requested" -eq 1 ] && kill -0 "$pid" 2>/dev/null; then' \
       '    continue' \
       '  fi' \
       '  break' \
       'done' \
       'trap - TERM INT' \
       'exit "$status"' \
       > /usr/local/bin/docker-entrypoint.sh \
    && chmod 0755 /usr/local/bin/docker-entrypoint.sh
COPY --from=backend-builder /out/elysia-api /usr/local/bin/elysia-api
WORKDIR /data
ENV HOME=/data
USER 65532:65532
EXPOSE 8765
VOLUME ["/data"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 CMD wget -q -T 2 -O /dev/null http://127.0.0.1:8765/health || exit 1
ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
CMD ["--config", "/data/config.json"]
