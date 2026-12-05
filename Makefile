VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build linux test vet clean
build:
	go build -trimpath -ldflags="$(LDFLAGS)" -o tinyalloy .
linux:
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/tinyalloy-linux-amd64 .
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/tinyalloy-linux-arm64 .
	cd dist && sha256sum tinyalloy-linux-* > SHA256SUMS 2>/dev/null || shasum -a 256 tinyalloy-linux-* > SHA256SUMS
test:
	go test ./...
vet:
	go vet ./...
	GOOS=linux go vet ./...
clean:
	rm -rf tinyalloy dist
