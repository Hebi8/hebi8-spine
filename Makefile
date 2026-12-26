GO_RACE_FLAGS ?= -parallel=4

.PHONY: check check-privacy check-test-health fmt-check vet build test test-fast test-ext

check: check-privacy check-test-health fmt-check vet build test

check-privacy:
	bash scripts/check-privacy.sh

check-test-health:
	bash scripts/check-test-health.sh

fmt-check:
	test -z "$$(gofmt -l .)"

vet:
	CGO_ENABLED=0 go vet ./...

build:
	CGO_ENABLED=0 go build ./...

test-fast:
	CGO_ENABLED=0 go test ./...
	$(MAKE) test-ext

test:
	CGO_ENABLED=0 go test -race $(GO_RACE_FLAGS) ./...
	$(MAKE) test-ext

test-ext:
	node --test extension/test/core.test.cjs
