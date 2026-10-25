PREFIX ?= $(HOME)/.local
BIN := $(PREFIX)/bin/cad
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

APP_DIR ?= $(HOME)/Applications
APP := $(APP_DIR)/CadDaemon.app

.PHONY: build launcher test install uninstall clean

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/cad ./cmd/cad

# Stable app-bundle launcher that holds macOS privacy grants (see launcher/main.swift).
launcher:
	rm -rf bin/CadDaemon.app
	mkdir -p bin/CadDaemon.app/Contents/MacOS
	cp launcher/Info.plist bin/CadDaemon.app/Contents/Info.plist
	swiftc -O -o bin/CadDaemon.app/Contents/MacOS/CadDaemon launcher/main.swift
	codesign --force --sign - --identifier com.jasonxu.cad bin/CadDaemon.app

test:
	go test ./...

# Build, copy to $(PREFIX)/bin, and (re)install the launchd agent.
# The launcher is only replaced when it changed, so its privacy grants survive.
install: build launcher
	install -d $(PREFIX)/bin
	install -m 0755 bin/cad $(BIN)
	@if cmp -s bin/CadDaemon.app/Contents/MacOS/CadDaemon $(APP)/Contents/MacOS/CadDaemon && \
	    cmp -s bin/CadDaemon.app/Contents/Info.plist $(APP)/Contents/Info.plist; then \
	  echo "launcher unchanged: $(APP)"; \
	else \
	  mkdir -p $(APP_DIR) && rm -rf $(APP) && cp -R bin/CadDaemon.app $(APP) && echo "installed launcher: $(APP)"; \
	fi
	$(BIN) install

uninstall:
	-$(BIN) uninstall
	rm -f $(BIN)
	rm -rf $(APP)

clean:
	rm -rf bin
