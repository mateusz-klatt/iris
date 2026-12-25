# Release builds never use cgo. The race detector needs it on some platforms, so tests enable it
# only for themselves. Nothing in Iris links C code.
GO ?= go
VERSION ?= dev

# web/go.mod keeps the Node workspace outside Go's recursive package discovery.
# Keep ./... for every Go-wide check: new application packages must count too.
.PHONY: test race compat fixtures build image web cov cov-check check-all lint vuln secrets pins refresh copilot-extension

# The CI tools under .github are outside ./... (GITHUB_TOOLS, below), so their tests are named:
# CI's check-all job tests some of them before it runs check-all, and this tests them all.
#
# internal/store can need more than Go's default of ten minutes for a package when the computer is
# busy. CI allows twenty minutes too.
test:
	$(GO) vet ./...
	CGO_ENABLED=0 $(GO) test -timeout 20m ./...
	CGO_ENABLED=0 $(GO) test $(GITHUB_TOOLS)

# The detector leaves out SQLite's transpiled C engine and its C runtime/allocator
# (modernc.org/sqlite/lib, modernc.org/libc/... and modernc.org/memory), where it spent most of
# its time. So it finds no race inside SQLite or its C heap. It watches everything else, and it
# must watch modernc.org/sqlite (the Go driver, which binds argument slices and uses sync.Map): the
# linker can take any package's copy of generic sync.Map code for the whole program, and an
# unwatched copy hides the order that a sync.Map gives and reports races in correct code. CI runs
# this target too.
RACE_GCFLAGS := -gcflags='modernc.org/sqlite/lib=-race=false' -gcflags='modernc.org/libc/...=-race=false' -gcflags='modernc.org/memory=-race=false'

race:
	CGO_ENABLED=1 $(GO) test -race $(RACE_GCFLAGS) -timeout=45m ./...

compat:
	$(GO) vet -tags compat ./...
	# Builds pinned historical iris binaries via git worktree; kept out of default targets so tests stay hermetic.
	# The ADR 039 M2 replay and matrix in internal/hook alone take about five minutes on a fast
	# host, so the default ten-minute test timeout is too tight for a CI runner.
	CGO_ENABLED=0 $(GO) test -timeout 30m -tags compat ./...

fixtures:
	CGO_ENABLED=0 $(GO) test ./internal/hook/...

# Copilot CLI loads an extension as a Node module, so the adapter between it and `iris watch` is
# JavaScript. Only this target needs Node: building and running Iris never does. Every statement,
# branch and function is covered, as in the Go code. The lcov file is what the Sonar scan reads in CI.
copilot-extension:
	node --test --experimental-test-coverage \
		--test-coverage-lines=100 --test-coverage-branches=100 --test-coverage-functions=100 \
		--test-reporter=spec --test-reporter-destination=stdout \
		--test-reporter=lcov --test-reporter-destination=copilot-extension.lcov \
		internal/integrate/copilotextension/watcher.test.mjs

build: web
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags="-X github.com/mateusz-klatt/iris/internal/buildinfo.Version=$(VERSION)" -o iris ./cmd/iris

# The Docker context excludes .git. Capture source identity here, before Node generates assets.
# A failed status check must not claim that the checkout is clean.
image:
	docker compose -f deploy/compose.yaml build --build-arg VERSION="$(VERSION)" --build-arg COMMIT="$(shell git rev-parse --verify HEAD)" --build-arg MODIFIED="$(if $(shell git status --porcelain --untracked-files=normal || echo unknown),true,false)"

# Rebuild the ignored embedded console. The tracked .keep lets plain Go builds
# compile without Node; such a binary reports a missing console until this runs.
# WEB_DIST names a console built elsewhere. The release job builds it in a job of its
# own, so no code from web/node_modules runs where its credentials are.
web:
ifeq ($(WEB_DIST),)
	npm ci --ignore-scripts --prefix web
	npm run build --prefix web
	rm -rf internal/webui/dist
	mkdir -p internal/webui/dist
	cp -a web/dist/. internal/webui/dist/
else
	test -f "$(WEB_DIST)/index.html"
	rm -rf internal/webui/dist
	mkdir -p internal/webui/dist
	cp -a "$(WEB_DIST)/." internal/webui/dist/
endif
	touch internal/webui/dist/.keep

cov:
	CGO_ENABLED=0 $(GO) test -timeout 20m -coverprofile=coverage.out ./...

# Every statement is covered. There is no threshold to negotiate, and the gate counts
# statements: a percentage rounds 10306 of 10309 to 100.0%.
cov-check:
	$(GO) run ./.github/covermerge -check coverage.out

# Static checks, run in CI by the check-all job. Each tool runs at a pinned version
# through `go run`, so nothing needs installing and go.mod does not change. Dependabot
# does not see these pins; bump them here.
GOLANGCI_LINT_VERSION ?= v2.16.0
GOVULNCHECK_VERSION ?= v1.10.0
GITLEAKS_VERSION ?= v8.30.1

check-all: lint vuln secrets pins

# The CI tools under .github are outside ./..., which skips dot directories, so lint and vet
# name each one. The list is every directory there with Go files, so a new tool is included.
GITHUB_TOOLS := $(patsubst %/,./%,$(sort $(dir $(wildcard .github/*/*.go))))

lint:
	$(GO) run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION) run ./... $(GITHUB_TOOLS)
	$(GO) vet $(GITHUB_TOOLS)

vuln:
	$(GO) run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

# Scan history reachable from this checkout, not unrelated fetched branches.
# CI overrides this with the PR's base..head or --all on a push to main.
# Git history scans do not check uncommitted changes; a shallow clone checks less history.
GITLEAKS_LOG_OPTS ?= HEAD
secrets:
	$(GO) run github.com/zricethezav/gitleaks/v8@$(GITLEAKS_VERSION) git --redact --no-banner --log-opts="$(GITLEAKS_LOG_OPTS)" .

pins:
	$(GO) run ./.github/pincheck .github/workflows

# Updates Go modules, web packages, the tool pins above, workflow actions (to the full SHA of
# their newest release) and Docker base digests, then runs test and check-all. It never
# commits: read its summary, then open a pull request. GITHUB_TOKEN raises GitHub's rate limit.
refresh:
	$(GO) run ./.github/refresh
