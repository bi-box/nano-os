.PHONY: build hub-c release deploy deploy-panel test vet clean

# Build the 2-binary NanoOS pair for linux/amd64
build: hub-c
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -ldflags="-s -w -buildid=" -o build/nano-full ./cmd/nano

# Build all-in-one static musl C Core (~108 KiB) + pre-gzipped UI assets
hub-c:
	go run scripts/build_c.go --arch amd64

# Build dual-arch (linux/amd64 + linux/arm64) 2-binary release tarballs + install.sh + SHA256SUMS
release:
	go run scripts/build.go --release

# 1-command SSH deploy to any Debian / Ubuntu / Alpine server (NANO_SSH_HOST=root@host)
deploy:
	go run scripts/deploy.go

# 1-command HTTP hot-upgrade & verification against a running panel (needs NANO_ADMIN_PASSWORD)
deploy-panel:
	go run scripts/deploy_panel.go --build --install --verify

test:
	go run scripts/build.go --test --release

vet:
	go vet ./...

clean:
	rm -rf build/dist build/nano-* build/hub_c.b64
