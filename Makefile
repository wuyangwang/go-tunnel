# GoTunnel build targets. Requires Go.
MODULE   := gotunnel
BIN_DIR  := bin
GUI_DIR  := out

.PHONY: all build gui test vet fmt clean

all: build gui

# Binaries; TLS is derived from the shared token, no certificate files.
build:
	go build -o $(BIN_DIR)/gotunnel-server ./cmd/server
	go build -o $(BIN_DIR)/gotunnel-client ./cmd/client

# Windows GUI app + NSIS installer, built with mygo (needs NSIS installed;
# on Windows mygo downloads it automatically).
# mygo resolves a relative -o against the app directory, so use an absolute path.
gui:
	go tool mygo build -platform windows/amd64 -o $(CURDIR)/$(GUI_DIR) ./cmd/client-gui

test:
	go test ./... -count=1

vet:
	go vet ./...

fmt:
	gofmt -l .

clean:
	rm -rf $(BIN_DIR) $(GUI_DIR)
