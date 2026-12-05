# Set GOCACHE in the environment where Go's default cache directory is not writable.

.PHONY: check fmt fmt-check vet test build cross

check: fmt-check vet test cross

fmt:
	gofmt -w .

fmt-check:
	@out="$$(gofmt -l .)"; if [ -n "$$out" ]; then echo "needs gofmt (run: make fmt):"; echo "$$out"; exit 1; fi

vet:
	go vet ./...
	GOOS=linux go vet ./...

test:
	go test -race -count=1 ./...

build:
	go build -o bin/jackstay ./cmd/jackstay

cross:
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o /dev/null ./...
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o /dev/null ./...
	GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -o /dev/null ./...
