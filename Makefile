# FastFarm developer Makefile (Wave 0 scaffold).
# Targets follow docs/WORK_PLAN.md §2: dev, test, lint, ui-build, docker.

BIN      := bin/fastfarm
GO       := go
PKG      := ./cmd/fastfarm

.PHONY: all build dev test vet lint ui-build ui-dev docker docker-run clean

all: lint test build

## build: compile the fastfarm binary into bin/
build:
	$(GO) build -o $(BIN) $(PKG)

## dev: build and run locally (requires FF_* env vars; see docs/GETTING_STARTED.md)
dev: build
	./$(BIN)

## test: run all tests with the race detector (WORK_PLAN exit gate)
test:
	$(GO) test -race ./...

## vet: static analysis (WORK_PLAN exit gate)
vet:
	$(GO) vet ./...

## lint: alias for vet (expand with golangci-lint when added)
lint: vet

## ui-build: build the embedded Web UI into web/dist
ui-build:
	cd web && npm ci && VITE_USE_MOCKS=false npm run build

## ui-dev: run the Vite dev server with proxy to :8080
ui-dev:
	cd web && npm run dev

## docker: build the multi-stage container image locally (Wave 3 Dockerfile)
docker:
	docker build -t fastfarm:dev .

## docker-run: run the local image with host networking for PXE testing
docker-run:
	docker run --rm -it --privileged --network host --cap-add NET_BIND_SERVICE \
		-v ./data:/data fastfarm:dev

## clean: remove build outputs (keeps the tracked web/dist/index.html placeholder)
clean:
	rm -rf bin coverage.txt
	if [ -d web/dist ]; then find web/dist -mindepth 1 -maxdepth 1 ! -name index.html -exec rm -rf {} +; fi
