BINARY := bin/tether
PREFIX ?= $(HOME)/.local

.PHONY: all build test vet install install-service clean

all: build

build:
	@mkdir -p bin
	CGO_ENABLED=0 go build -o $(BINARY) ./cmd/tether

test:
	CGO_ENABLED=0 go test -v ./...

vet:
	CGO_ENABLED=0 go vet ./...

install: build
	install -Dm755 $(BINARY) $(PREFIX)/bin/tether

install-service: install
	install -Dm644 contrib/tether-tray.service $(HOME)/.config/systemd/user/tether-tray.service
	@echo "Run: systemctl --user daemon-reload && systemctl --user enable --now tether-tray.service"

clean:
	rm -rf bin
