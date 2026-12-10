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

# Run the Linux distro install test (.github/workflows/test-shipped.yml) for a released version, as the
# release router does after a ship: make test-shipped VERSION=v2.6.0
.PHONY: test-shipped
test-shipped:
	@case "$(VERSION)" in v[0-9]*) ;; *) echo "usage: make test-shipped VERSION=v<x.y.z>" >&2; exit 1;; esac
	gh workflow run test-shipped.yml --ref develop -f version=$(VERSION)
