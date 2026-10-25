PREFIX ?= $(HOME)/.local
BIN := $(PREFIX)/bin/cad
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build test install uninstall clean

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/cad ./cmd/cad

test:
	go test ./...

# Build, copy to $(PREFIX)/bin, and (re)install the launchd agent.
install: build
	install -d $(PREFIX)/bin
	install -m 0755 bin/cad $(BIN)
	$(BIN) install

uninstall:
	-$(BIN) uninstall
	rm -f $(BIN)

clean:
	rm -rf bin
