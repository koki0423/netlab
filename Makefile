.PHONY: build frontend
frontend:
	cd frontend && npm ci && npm run build
build: frontend
	mkdir -p bin
	go build -o bin/netlab-web ./cmd/netlab-web
	go build -o bin/netlab-agent ./cmd/netlab-agent
	go build -o bin/netlabctl ./cmd/netlabctl
