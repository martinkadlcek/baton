.PHONY: check test lint ui build release export notices notices-check example-config example-config-check denylist
VERSION ?= $(shell git describe --tags --exact-match --match 'v*' 2>/dev/null)
# A development build is named after the nearest tag and the commit; a build outside a git checkout (the public
# export, a source archive) is "dev" unless VERSION is given. Never "-dirty": a release version is a tag.
DEV_VERSION := $(or $(VERSION),$(shell git describe --tags --match 'v*' 2>/dev/null),dev)

check: lint test
lint:
	@test -z "$$(gofmt -l cmd internal)" || (gofmt -l cmd internal; exit 1)
	go vet ./...
	golangci-lint run ./...
test:
	bash makefile_test.sh
	go test -race ./...
	@test ! -x scripts/drop-paths_test.sh || scripts/drop-paths_test.sh
ui:
	@test ! -L web/node_modules || { echo "web/node_modules is a link: npm ci would empty the folder it points to. Remove the link first."; exit 2; }
	cd web && npm ci && npm run build
build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(DEV_VERSION)" -o bin/baton ./cmd/baton

# make release VERSION=v1.2.3 (or on a commit that carries the tag): archives, SBOMs and SHA256SUMS in dist/.
release: ui
	@test -n "$(VERSION)" || { echo "make release VERSION=vMAJOR.MINOR.PATCH (or run it on a tagged commit)"; exit 2; }
	scripts/build-release.sh "$(VERSION)" dist

# THIRD_PARTY_NOTICES.md and config.example.toml are generated; the checks run in CI.
notices: ui
	go run ./cmd/release-tool notices
notices-check:
	go run ./cmd/release-tool notices -check
example-config:
	go run ./cmd/release-tool example-config
example-config-check:
	go run ./cmd/release-tool example-config -check

# Maintainer only (needs the private denylist, which the public repository does not have):
# make export OUT=/path/to/empty-dir builds, scans and tests the public tree from the committed HEAD.
export:
	@test -x scripts/export-public.sh || { echo "make export is a maintainer target: the export script is not part of the public repository"; exit 2; }
	@test -n "$(OUT)" || { echo "make export OUT=<empty directory outside this repository>"; exit 2; }
	scripts/export-public.sh "$(OUT)"
# Refresh the denylist from this machine's projects (review the diff).
denylist:
	@test -x scripts/denylist-refresh.sh || { echo "make denylist is a maintainer target: not part of the public repository"; exit 2; }
	scripts/denylist-refresh.sh
