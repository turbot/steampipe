OUTPUT_DIR?=/usr/local/bin

build:
	$(eval TIMESTAMP := $(shell date +%Y%m%d%H%M%S))
	$(eval GIT_BRANCH := $(shell git rev-parse --abbrev-ref HEAD | sed 's/[\/_]/-/g' | sed 's/[^a-zA-Z0-9.-]//g'))

	go build -o $(OUTPUT_DIR) -ldflags "-X main.version=0.0.0-dev-$(GIT_BRANCH).$(TIMESTAMP)" .

all:
	$(MAKE) -C pkg/pluginmanager_service
	$(MAKE) -C ui/dashboard
	$(eval TIMESTAMP := $(shell date +%Y%m%d%H%M%S))
	$(eval GIT_BRANCH := $(shell git rev-parse --abbrev-ref HEAD | sed 's/[\/_]/-/g' | sed 's/[^a-zA-Z0-9.-]//g'))

	go build -o $(OUTPUT_DIR) -ldflags "-X main.version=0.0.0-dev-$(GIT_BRANCH).$(TIMESTAMP)" .

# The checks the PR test (.github/workflows/test-pr.yml) runs on a pull request, except the acceptance blocks that need
# a cloud account (`cloud` and `snapshot`, which skip themselves on a pull request and run after each merge to develop).
# Keep the golangci-lint version in step with .github/workflows/10-test-lint.yaml, and the file list with the
# test_block matrix in .github/workflows/11-test-acceptance.yaml. The acceptance files `service`, `force_stop` and
# `ssl` stop every steampipe service on this machine.
.PHONY: test-pr
test-pr:
	go test -timeout 30s ./...
	d=$$(mktemp -d) && GOBIN="$$d" go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 && GOOS=linux "$$d/golangci-lint" run --timeout=10m; rc=$$?; rm -rf "$$d"; exit $$rc
	tests/acceptance/run-local.sh migration brew installation plugin connection_config service settings ssl pg_hba blank_aggregators search_path chaos_and_query date_time_types dynamic_schema dynamic_aggregators cache performance config_precedence schema_cloning exit_codes force_stop

# Run the Linux distro install test (.github/workflows/test-shipped.yml) for a released version, as the
# release router does after a ship: make test-shipped VERSION=v2.6.0
.PHONY: test-shipped
test-shipped:
	@case "$(VERSION)" in v[0-9]*) ;; *) echo "usage: make test-shipped VERSION=v<x.y.z>" >&2; exit 1;; esac
	gh workflow run test-shipped.yml --ref develop -f version=$(VERSION)
