FROM --platform=$BUILDPLATFORM golang:1.24-bookworm AS builder

ARG TARGETOS=linux
ARG TARGETARCH
ARG BUILDARCH

WORKDIR /src

RUN apt-get update && apt-get install -y --no-install-recommends build-essential && \
    if [ "${BUILDARCH}" != "${TARGETARCH}" ]; then \
        case "${TARGETARCH}" in \
            arm64) apt-get install -y --no-install-recommends gcc-aarch64-linux-gnu g++-aarch64-linux-gnu ;; \
            amd64) apt-get install -y --no-install-recommends gcc-x86-64-linux-gnu g++-x86-64-linux-gnu ;; \
            *) echo "Unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
        esac; \
    fi && \
    rm -rf /var/lib/apt/lists/*

COPY go.mod go.sum ./
COPY vendor ./vendor
COPY assets ./assets
COPY cmd ./cmd
COPY internal ./internal
COPY web ./web

RUN set -eu; \
    mkdir -p /out; \
    if [ -z "${TARGETARCH:-}" ] || [ "${BUILDARCH:-}" = "${TARGETARCH}" ]; then \
        LIBSTDCPP_DIR="$(dirname "$(g++ -print-file-name=libstdc++.so)")"; \
        CGO_ENABLED=1 CGO_LDFLAGS="-L${LIBSTDCPP_DIR}" go build -trimpath -ldflags "-s -w" -o /out/thoughtflow ./cmd/thoughtflow; \
    else \
        case "${TARGETARCH}" in \
            arm64) export CC=aarch64-linux-gnu-gcc CXX=aarch64-linux-gnu-g++ ;; \
            amd64) export CC=x86_64-linux-gnu-gcc CXX=x86_64-linux-gnu-g++ ;; \
            *) echo "Unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
        esac; \
        LIBSTDCPP_DIR="$(dirname "$(${CXX} -print-file-name=libstdc++.so)")"; \
        GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" CGO_ENABLED=1 CGO_LDFLAGS="-L${LIBSTDCPP_DIR}" go build -trimpath -ldflags "-s -w" -o /out/thoughtflow ./cmd/thoughtflow; \
    fi

FROM debian:bookworm-slim

LABEL org.opencontainers.image.title="ThoughtFlow" \
      org.opencontainers.image.description="Local-first thought capture, refinement, search, and topic composition service" \
      org.opencontainers.image.source="https://github.com/muidea/thought-flow" \
      org.opencontainers.image.licenses="MIT"

RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates git libstdc++6 tzdata && \
    rm -rf /var/lib/apt/lists/* && \
    git config --system init.defaultBranch main && \
    git config --system safe.directory /data/workspace && \
    git config --system user.name "ThoughtFlow" && \
    git config --system user.email "thoughtflow@localhost"

RUN groupadd --gid 10001 thoughtflow && \
    useradd --uid 10001 --gid 10001 --home-dir /home/thoughtflow --create-home --shell /usr/sbin/nologin thoughtflow && \
    mkdir -p /config /data/workspace /data/runtime && \
    chown -R thoughtflow:thoughtflow /config /data /home/thoughtflow

COPY --from=builder /out/thoughtflow /usr/local/bin/thoughtflow
COPY deploy/docker/application.toml /config/application.toml

ENV TZ=UTC \
    GIT_AUTHOR_NAME="ThoughtFlow" \
    GIT_AUTHOR_EMAIL="thoughtflow@localhost" \
    GIT_COMMITTER_NAME="ThoughtFlow" \
    GIT_COMMITTER_EMAIL="thoughtflow@localhost"

USER thoughtflow
WORKDIR /data

EXPOSE 8080
VOLUME ["/data/workspace", "/data/runtime"]

HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
    CMD ["/usr/local/bin/thoughtflow", "healthcheck", "--config-dir", "/config", "--timeout", "4s"]

ENTRYPOINT ["/usr/local/bin/thoughtflow"]
CMD ["--config-dir", "/config"]
