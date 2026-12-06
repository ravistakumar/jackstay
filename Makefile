# Set GOCACHE in the environment where Go's default cache directory is not writable.

.PHONY: check fmt fmt-check vet test soak build cross demo e2e vulncheck dist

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

# The random-kill soak at 100 iterations (the normal suite runs 8).
# Replay a failing iteration with the JACKSTAY_SOAK_SEED it prints.
soak:
	JACKSTAY_SOAK=100 go test -race -count=1 -timeout 30m -run '^TestSoak$$' ./internal/crashtest/

build:
	go build -o bin/jackstay ./cmd/jackstay

# The crash demo: kill -9 the daemon mid-step, watch the run finish with the
# step run once, then watch verify catch a flipped byte. About 15 seconds;
# everything happens in a temporary directory.
demo:
	sh examples/crash-demo/run.sh

# The documented CLI flows end to end, in a temporary directory: gates,
# loops, reject, failure and retry, cancel, refusals. About 20 seconds.
e2e:
	sh scripts/e2e.sh

# Known vulnerabilities reachable from jackstay's code, in the standard
# library of the Go you build with. Needs network access.
GOVULNCHECK_VERSION = v1.10.0
vulncheck:
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

# The release archives and SHA256SUMS in dist/, for linux and darwin,
# amd64 and arm64: make dist VERSION=v1.2.3 (see docs/releasing.md). make
# exports VERSION to the script, which checks it; it is not put in the
# command line here.
dist:
	sh scripts/dist.sh

cross:
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o /dev/null ./...
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o /dev/null ./...
	GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -o /dev/null ./...
