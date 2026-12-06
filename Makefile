VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null | sed 's/^v//' || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
GOBUILD := CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)"
PKG := dist/hassbridge-$(VERSION)

.PHONY: all build test package clean

all: build

build:
	GOOS=linux GOARCH=arm GOARM=7 $(GOBUILD) -o dist/bin/hassbridge-linux-arm .
	GOOS=linux GOARCH=arm64       $(GOBUILD) -o dist/bin/hassbridge-linux-arm64 .
	GOOS=linux GOARCH=amd64       $(GOBUILD) -o dist/bin/hassbridge-linux-amd64 .

test:
	go vet ./...
	go test ./...

# Release tarball: what you pipe to the TV (see README).
package: build
	rm -rf $(PKG) && mkdir -p $(PKG)/bin
	cp dist/bin/hassbridge-linux-arm dist/bin/hassbridge-linux-arm64 $(PKG)/bin/
	cp scripts/install.sh scripts/run.sh scripts/uninstall.sh scripts/init.d-hassbridge $(PKG)/
	tar -C dist -czf $(PKG).tar.gz hassbridge-$(VERSION)
	@echo "built $(PKG).tar.gz"

clean:
	rm -rf dist
