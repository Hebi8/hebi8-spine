GO_RACE_FLAGS ?= -parallel=4

.PHONY: check check-privacy check-test-health fmt-check vet build test test-fast desktop-check

check: check-privacy check-test-health fmt-check vet build test desktop-check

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
	cd desktop && CGO_ENABLED=0 go test ./...

test:
	CGO_ENABLED=0 go test -race $(GO_RACE_FLAGS) ./...

desktop-check:
	bash -n desktop/scripts/*.sh
	npm --prefix desktop/web test
	npm --prefix desktop/web run build
	cd desktop && CGO_ENABLED=0 go vet ./...
	cd desktop && CGO_ENABLED=0 go build ./...
	cd desktop && CGO_ENABLED=0 go test -race $(GO_RACE_FLAGS) ./...
