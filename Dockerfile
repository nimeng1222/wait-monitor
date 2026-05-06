FROM alpine:3.21

WORKDIR /app

# Docker buildx 会在构建时自动填充这些变量
ARG TARGETOS
ARG TARGETARCH

RUN apk add --no-cache tzdata \
    && addgroup -S wait \
    && adduser -S -G wait wait

COPY wait-${TARGETOS}-${TARGETARCH} /app/wait

RUN chmod +x /app/wait \
    && chown -R wait:wait /app

ENV GIN_MODE=release
ENV WAIT_DB_TYPE=sqlite
ENV WAIT_DB_FILE=/app/data/wait.db
ENV WAIT_LISTEN=0.0.0.0:25774
# NOTE: MySQL support is not yet enabled. The following env vars are reserved
# for future use and have no effect when WAIT_DB_TYPE=sqlite.
# WAIT_DB_HOST, WAIT_DB_PORT, WAIT_DB_USER, WAIT_DB_PASS, WAIT_DB_NAME

EXPOSE 25774

USER wait

CMD ["/app/wait", "server"]
