# syntax=docker/dockerfile:1

# ============================================================
# 第一阶段：编译 Go 二进制
#   - CGO_ENABLED=0：modernc.org/sqlite 是纯 Go 实现，无需 CGO，
#     交叉编译 / 静态链接都没问题
#   - -mod=vendor：依赖已 vendor 进仓库，构建时不需要联网拉模块，
#     规避本机 / GitHub 直连被墙的问题
#   - 前端用 embed.FS 打进二进制，这一阶段不需要 node
# ============================================================
FROM golang:1.24-alpine AS builder

ARG TARGETOS=linux
ARG TARGETARCH=amd64

ENV CGO_ENABLED=0 \
    GOFLAGS=-mod=vendor \
    GOTOOLCHAIN=local

WORKDIR /src

# 拷贝源码（vendor/ 已在仓库里，不再需要 go mod download）
COPY . .

# 编译两个二进制：
#   live-monitor                 主服务
#   live-monitor-clawbot-login   终端扫码登录微信 ClawBot（无浏览器环境的兜底）
RUN --mount=type=cache,target=/root/.cache/go-build \
    GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -mod=vendor -trimpath -ldflags="-s -w" -o /out/live-monitor ./cmd/server && \
    GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -mod=vendor -trimpath -ldflags="-s -w" -o /out/live-monitor-clawbot-login ./cmd/clawbot-login

# ============================================================
# 第二阶段：运行镜像
#   - alpine + ca-certificates + tzdata（需要北京时间与 HTTPS）
#   - 内置用户 app，可在构建时通过 PUID/PGID 对齐宿主机用户，
#     避免挂载 ./data 后出现 "readonly database"
# ============================================================
FROM alpine:3.20

RUN apk add --no-cache ca-certificates tzdata wget \
    && addgroup -S app && adduser -S -G app app

# PUID / PGID 对齐宿主机用户（Linux 常见为 1000）。
# 例如宿主机用户是 uid 1000 时，./data 归 root 之外的该用户所有，
# 容器内以同一 uid 运行才能写入数据库。
ARG PUID=1000
ARG PGID=1000
RUN if [ "$(id -u app)" != "$PUID" ] || [ "$(id -g app)" != "$PGID" ]; then \
        deluser app 2>/dev/null || true; \
        addgroup -g "$PGID" app 2>/dev/null || true; \
        adduser -S -u "$PUID" -G app app; \
    fi \
    && mkdir -p /data /app \
    && chown -R "$PUID:$PGID" /data /app

ENV TZ=Asia/Shanghai \
    LISTEN_ADDR=:8080 \
    DB_PATH=/data/monitor.db

WORKDIR /app

COPY --from=builder /out/live-monitor /app/live-monitor
COPY --from=builder /out/live-monitor-clawbot-login /app/live-monitor-clawbot-login

USER app

EXPOSE 8080

# 健康检查用公开的 /api/auth/config（无需登录）
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD wget -qO- http://127.0.0.1:8080/api/auth/config >/dev/null || exit 1

ENTRYPOINT ["/app/live-monitor"]
