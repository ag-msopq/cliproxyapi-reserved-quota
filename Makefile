.PHONY: build build-local test integration

# The Docker build does not need Go on the host.
GOOS ?= $(shell go env GOOS 2>/dev/null)
EXT := $(if $(filter darwin,$(GOOS)),dylib,$(if $(filter windows,$(GOOS)),dll,so))

build:
	docker buildx build --output type=local,dest=dist .

build-local:
	mkdir -p dist
	CGO_ENABLED=1 go build -trimpath -buildvcs=false -mod=readonly -buildmode=c-shared -o dist/reserved-quota.$(EXT) .

test:
	go vet ./...
	go test -race -shuffle=on ./...

integration:
	@test -n "$(CPA)" || (echo 'Set CPA to a local, plugin-enabled CLIProxyAPI binary'; exit 1)
	CPA="$(CPA)" python3 tests/integration.py
