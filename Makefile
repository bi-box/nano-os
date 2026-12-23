.PHONY: build cross test vet clean all

build:
	CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="-s -w -buildid=" -o build/nano ./cmd/nano

cross:
	go run scripts/build.go --all

test:
	go vet ./...
	go test -race ./...

all: test cross

clean:
	rm -rf build
