# Ultra-minimal ~12 MiB Alpine container image running the 2-binary NanoOS architecture
# Build: docker build -t nanoos:latest .
# Run:   docker run -d --name nanoos -p 8080:80 -v nanoos-data:/opt/nano/data nanoos:latest

FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS builder
ARG TARGETARCH
RUN apk add --no-cache curl xz
WORKDIR /src
COPY . .
RUN curl -fsSL https://ziglang.org/download/0.13.0/zig-linux-x86_64-0.13.0.tar.xz | tar -xJ -C /usr/local \
 && ln -s /usr/local/zig-linux-x86_64-0.13.0/zig /usr/local/bin/zig \
 && go run scripts/build_c.go --arch "${TARGETARCH:-amd64}" \
 && if [ "${TARGETARCH:-amd64}" = "arm64" ]; then cp build/nano-hub-c-linux-arm64 build/nano; else cp build/nano-hub-c build/nano; fi \
 && CGO_ENABLED=0 GOOS=linux GOARCH="${TARGETARCH:-amd64}" go build -trimpath -buildvcs=false -ldflags="-s -w -buildid=" -o build/nano-full ./cmd/nano

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata
WORKDIR /opt/nano
COPY --from=builder /src/build/nano /opt/nano/nano
COPY --from=builder /src/build/nano-full /opt/nano/nano-full
RUN mkdir -p /opt/nano/data/tmp && chmod 700 /opt/nano/data /opt/nano/data/tmp \
 && ln -sf /opt/nano/nano-full /usr/local/bin/nano-cli
ENV NANO_LISTEN=:80 NANO_DATA_DIR=/opt/nano/data NANO_BIN_DIR=/opt/nano TMPDIR=/opt/nano/data/tmp
EXPOSE 80
VOLUME ["/opt/nano/data"]
ENTRYPOINT ["/opt/nano/nano", "hub"]
