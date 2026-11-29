BINARY := hermod
BIN_DIR := bin

# Platforms cross-compiled by `make release`, as GOOS/GOARCH pairs. Override on
# the command line, e.g. `make release PLATFORMS="linux/amd64 darwin/arm64"`.
PLATFORMS ?= linux/amd64 linux/arm64 darwin/amd64 darwin/arm64

# How long one package's tests may run before go test stops them and prints
# where each goroutine waits; the packages run side by side, so it bounds the
# whole run too. Override on the command line, e.g. `make test TEST_TIMEOUT=5m`.
TEST_TIMEOUT ?= 60s

# Everything a build depends on; a release binary older than any of these is stale.
SOURCES := go.mod go.sum $(shell find . -name '*.go' -not -path './$(BIN_DIR)/*')

# Where `go install` places the binary: honor GOBIN if set, else GOPATH/bin.
ifdef GOBIN
GO_BIN_DIR := $(GOBIN)
else
GO_BIN_DIR := $(shell go env GOPATH)/bin
endif
HERMOD := $(GO_BIN_DIR)/$(BINARY)

# bash-completion (v2) lazy-loads per-command scripts from here by command name.
XDG_DATA_HOME ?= $(HOME)/.local/share
COMPLETION_DIR := $(XDG_DATA_HOME)/bash-completion/completions
COMPLETION := $(COMPLETION_DIR)/$(BINARY)

.DEFAULT_GOAL := build

.PHONY: build
build: $(BIN_DIR)/$(BINARY) ## Compile the hermod binary into ./bin

$(BIN_DIR)/$(BINARY): $(SOURCES)
	go build -o $@ .

.PHONY: test
test: ## Run the test suite, each package within TEST_TIMEOUT
	go test -timeout $(TEST_TIMEOUT) ./...

.PHONY: lint
lint: fmt-check vet ## Run all static checks (gofmt + go vet)

.PHONY: vet
vet: ## Run go vet
	go vet ./...

.PHONY: fmt
fmt: ## Format the code in place
	gofmt -w .

.PHONY: fmt-check
fmt-check: ## Fail if any file is not gofmt-clean
	@unformatted=$$(gofmt -l .); \
	if [ -n "$$unformatted" ]; then \
		echo "gofmt needed on:"; echo "$$unformatted"; exit 1; \
	fi

# The stand-in: hermod started as `claude` runs `hermod attach -- claude ARGS…`,
# for Air's terminal to start as its Claude executable. The default is off PATH,
# so a local claude stays the one a shell finds; `hermod air configure` reports
# it there. Override to put it elsewhere, e.g. `make install STANDIN=~/bin/claude`.
STANDIN ?= $(XDG_DATA_HOME)/hermod/bin/claude

.PHONY: install
install: $(HERMOD) $(COMPLETION) standin ## Install to $GOBIN, (re)generate bash completions and link the claude stand-in

# Install the hermod binary to $GOBIN
$(HERMOD): $(SOURCES)
	go install .

# Always relinked: cheap, and it repairs a link left pointing elsewhere.
.PHONY: standin
standin: $(HERMOD)
	@mkdir -p $(dir $(STANDIN))
	ln -sfn $(HERMOD) $(STANDIN)

# Generate completion script whenever the installed binary changes
$(COMPLETION): $(HERMOD)
	@mkdir -p $(@D)
	$< completion bash > $@

.PHONY: release
release: $(foreach p,$(PLATFORMS),$(BIN_DIR)/$(BINARY)-$(subst /,-,$(p))) ## Cross-compile a static binary for every platform in PLATFORMS

# Real file targets (bin/hermod-<os>-<arch>): Make skips any binary already newer
# than every source, so an unchanged tree rebuilds nothing. `%` is e.g. linux-amd64.
$(BIN_DIR)/$(BINARY)-%: os = $(word 1,$(subst -, ,$*))
$(BIN_DIR)/$(BINARY)-%: arch = $(word 2,$(subst -, ,$*))
$(BIN_DIR)/$(BINARY)-%: $(SOURCES)
	CGO_ENABLED=0 GOOS=$(os) GOARCH=$(arch) go build -o $@ .

.PHONY: clean
clean: ## Remove build artifacts
	rm -rf $(BIN_DIR)

.PHONY: help
help: ## List available targets
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) \
		| awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-12s\033[0m %s\n", $$1, $$2}'
