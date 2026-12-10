FROM alpine:3.21

WORKDIR /app

# Docker buildx 会在构建时自动填充这些变量
ARG TARGETOS
ARG TARGETARCH

RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -S wait \
    && adduser -S -G wait wait

COPY --chown=root:root wait-${TARGETOS}-${TARGETARCH} /app/wait

RUN chmod 0755 /app/wait \
    && mkdir -p /app/data \
    && chown -R wait:wait /app/data \
    && chmod 0700 /app/data

ENV GIN_MODE=release
ENV WAIT_DB_TYPE=sqlite
ENV WAIT_DB_FILE=/app/data/wait.db
ENV WAIT_LISTEN=0.0.0.0:25774
# Go runtime 内存软上限（review-P1 #18）。
# GOMEMLIMIT 让 runtime 感知容器内存上限，在接近上限时更积极地 GC，避免 OOM kill。
# 400MiB 是监控服务端的保守默认（不含 SQLite page cache 的突发）。
# 部署时按容器实际内存调整：建议设为容器 memory limit 的 80%（留余量给 CGO/sqlite）。
# Go 1.19+ runtime 会自动读这个 env，无需代码处理。
# GOGC 调到 200：监控服务端是长驻进程、大量短生命周期对象（report/json 帧），
# 默认 GOGC=100 会频繁 GC；调高一倍降低 GC 频率换吞吐，GOMEMLIMIT 仍兜底防 OOM。
ENV GOMEMLIMIT=400MiB
ENV GOGC=200

EXPOSE 25774

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD wget -qO- http://127.0.0.1:25774/ping || exit 1

USER wait

CMD ["/app/wait", "server"]
