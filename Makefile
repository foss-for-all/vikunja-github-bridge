# ghvk

VERSION  ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS  := -s -w -X main.version=$(VERSION)
GOFLAGS  := -trimpath
ARCHES   := amd64 arm64 riscv64
BIN      := ghvk
DIST     := dist

.PHONY: all build test vet check clean dist image

all: check build

build:
	CGO_ENABLED=0 go build $(GOFLAGS) -ldflags="$(LDFLAGS)" -o $(BIN) ./cmd/ghvk

test:
	go test -race ./...

vet:
	go vet ./...

check: vet test

# Static binaries for every supported target. CGO stays off: the image is
# built FROM scratch upwards and a cgo dependency would link against a libc
# that is not there (DEPLOY 4.4).
dist:
	@mkdir -p $(DIST)
	@for arch in $(ARCHES); do \
		echo "linux/$$arch"; \
		CGO_ENABLED=0 GOOS=linux GOARCH=$$arch \
			go build $(GOFLAGS) -ldflags="$(LDFLAGS)" -o $(DIST)/$(BIN)-linux-$$arch ./cmd/ghvk || exit 1; \
	done

image:
	docker build -t ghvk:$(VERSION) --build-arg VERSION=$(VERSION) .

clean:
	rm -f $(BIN)
	rm -rf $(DIST)
