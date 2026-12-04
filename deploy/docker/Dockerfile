# syntax=docker/dockerfile:1
# GeZi-Web —— linux/amd64 极简零依赖 Docker 镜像（FROM scratch）
# 在仓库根目录执行：
#   docker build --platform linux/amd64 -f deploy/docker/Dockerfile -t gezi-web:latest .

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder
ARG TARGETARCH=amd64
ARG VERSION=2.4.6
WORKDIR /build/src
RUN apk add --no-cache ca-certificates
COPY src/ ./
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w -X main.Version=${VERSION}" -o /out/gezi ./cmd/gezi && \
    mkdir -p /rootfs/config /rootfs/downloads /rootfs/tmp && \
    chmod 0777 /rootfs/config /rootfs/downloads && \
    chmod 1777 /rootfs/tmp

FROM scratch
ARG VERSION=2.4.6
LABEL org.opencontainers.image.title="GeZi-Web" \
      org.opencontainers.image.description="Cross-platform multi-cloud downloader (Pure Go stdlib + Embedded WebUI)" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.licenses="AGPL-3.0-or-later" \
      org.opencontainers.image.source="https://github.com/east90/gezi-download-webui"
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /rootfs/config /config
COPY --from=builder /rootfs/downloads /downloads
COPY --from=builder /rootfs/tmp /tmp
COPY --from=builder /out/gezi /gezi

ENV PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" \
    TZ="Asia/Shanghai" \
    GEZI_ADDR="0.0.0.0:8976" \
    GEZI_DATA_DIR="/config" \
    GEZI_DOWNLOAD_DIR="/downloads"

WORKDIR /
EXPOSE 8976
VOLUME ["/config", "/downloads"]
ENTRYPOINT ["/gezi"]
