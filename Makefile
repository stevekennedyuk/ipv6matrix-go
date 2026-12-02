VERSION ?= dev

.PHONY: build test check linux

build:
	go build -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/ipv6matrix-go ./cmd/ipv6matrix-go

test:
	go test -race ./...

check:
	go vet ./...
	go test ./...

linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/ipv6matrix-go-linux-amd64 ./cmd/ipv6matrix-go
