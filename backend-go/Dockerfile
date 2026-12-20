# GotoHP Monitor — multi-arch Go build (~10MB binary, ~30MB image)
FROM --platform=$BUILDPLATFORM golang:1.25-alpine AS build
ARG TARGETOS=linux
ARG TARGETARCH=amd64
WORKDIR /src
ARG GOPROXY=https://goproxy.cn,direct
COPY backend-go/go.mod backend-go/go.sum ./
RUN GOPROXY=${GOPROXY} go mod download
COPY backend-go/ ./
# Older Intel NAS CPUs (e.g. Xeon E3-1265L V2 / Celeron) lack AVX2: GOAMD64=v2 ensures compatibility on amd64.
RUN GOAMD64_VAL="" && [ "${TARGETARCH}" = "amd64" ] && GOAMD64_VAL="v2" || true; \
    GOOS=${TARGETOS} GOARCH=${TARGETARCH} GOAMD64=${GOAMD64_VAL} CGO_ENABLED=0 \
    go build -trimpath -ldflags "-s -w" -o /out/gotohp-monitor ./cmd/server

FROM alpine:3.20
ARG GOTOHP_BIN=vendor/gotohp-cli
# Python + gpmc: the Google Photos mobile protocol is reverse engineered and
# has no published schema, so the cloud index is pulled by the upstream
# Python package (https://pypi.org/project/gpmc/) instead of a hand-written
# Go copy. Keeping the protocol in one place means it can be upgraded with a
# plain `pip install -U gpmc`.
RUN apk add --no-cache ca-certificates tzdata python3 py3-pip
RUN pip3 install --no-cache-dir --break-system-packages gpmc==0.9.0
WORKDIR /app
COPY --from=build /out/gotohp-monitor /app/gotohp-monitor
COPY --chmod=755 ${GOTOHP_BIN} /app/vendor/gotohp-cli
COPY backend-go/scripts/gpmc_sync.py /app/scripts/gpmc_sync.py
ENV GOTOHP_COMMAND=/app/vendor/gotohp-cli \
    GPMC_SYNC_SCRIPT=/app/scripts/gpmc_sync.py \
    GPMC_PYTHON=python3 \
    DATA_DIR=/data \
    WORK_DIR=/work \
    LIBRARY_ROOT=/library \
    DOWNLOAD_DIR=/download_target \
    DOWNLOAD_MOUNT=FromGoogle \
    TZ=Asia/Shanghai \
    TRANSFER_MAX_RETRIES=3
EXPOSE 8300
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s CMD wget -q -O- http://127.0.0.1:8300/api/health || exit 1
ENTRYPOINT ["/app/gotohp-monitor"]
