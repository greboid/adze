<<<<<<< Updated upstream
FROM golang:1.27.5-alpine AS builder
||||||| Stash base
FROM golang:1.27.2-alpine AS builder
=======
ARG BUILDPLATFORM

FROM --platform=${BUILDPLATFORM:-linux/amd64} golang:1.27.2-alpine AS builder

ARG TARGETOS
ARG TARGETARCH
>>>>>>> Stashed changes

WORKDIR /app
COPY go.mod go.sum /app/
RUN go mod download
COPY . /app
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -tags netgo,opusergo -a -trimpath -ldflags='-w -extldflags "-static" -buildid=' -o main .

<<<<<<< Updated upstream
FROM alpine:3.25.1 AS secret-env
||||||| Stash base
FROM alpine:3.25 AS secret-env
=======
FROM --platform=${BUILDPLATFORM:-linux/amd64} rust:1.100.1-alpine3.25 AS secret-env
>>>>>>> Stashed changes

ARG TARGETARCH
ARG SECRET_ENV_TAG="v0.2.0"

RUN apk add --no-cache git=2.56.1-r0
RUN git clone --depth=1 -b $SECRET_ENV_TAG https://git.mouse-lake.ts.net/greboid/secret-env /src
WORKDIR /src
# rust-lld links the static musl binary for the target without a cross gcc.
RUN case "${TARGETARCH:-amd64}" in \
      amd64) target=x86_64-unknown-linux-musl ;; \
      arm64) target=aarch64-unknown-linux-musl ;; \
      *) echo "unsupported arch ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
    && rustup target add "$target" \
    && RUSTFLAGS='-C target-feature=+crt-static -C linker=rust-lld' cargo build --release --locked --target "$target" \
    && cp "target/$target/release/secret-env" /secret-env

FROM ghcr.io/greboid/dockerbase/root:1.20261204.0

COPY --from=builder /app/main /usr/libexec/secret-env/adze
COPY --from=secret-env /secret-env /adze
COPY secret-env.conf /etc/secret-env/adze.conf
CMD ["/adze"]
