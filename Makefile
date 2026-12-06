BIN := bin/tops
VERSION ?= $(shell git describe --tags --always --dirty)
LDFLAGS := -s -w -X github.com/2SSK/tops/internal/cli.Version=$(VERSION)

# One Temporal version per supported minor; make generate writes catalog-<minor>.json.
CATALOG_VERSIONS := $(shell cat tools/cataloggen/versions.txt)

.PHONY: build build-linux test helper-test cover lint vuln cross check generate clean lab-up lab-down lab-renew lab-reset e2e

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/tops/

# The helpers a workstation of another OS or arch uploads: tops looks for them beside itself.
build-linux:
	for arch in amd64 arm64; do \
		CGO_ENABLED=0 GOOS=linux GOARCH=$$arch go build -trimpath -ldflags "$(LDFLAGS)" -o bin/tops-linux-$$arch ./cmd/tops || exit 1; \
	done

test:
	go test -race -coverprofile=coverage.out ./...
	go -C tools/cataloggen test -race ./...

# The real SSH path against systemd containers: needs docker. The tests start and remove them.
helper-test: build
	docker build --quiet --tag tops-helper-test test/helper
	go test -tags helper -count=1 -run '^TestHelper' ./internal/remote/ ./internal/datastore/...

lint:
	golangci-lint run
	cd tools/cataloggen && golangci-lint run

cover:
	awk -f tools/cover.awk coverage.out

# Scan with the Go that CI and releases build with (go.mod's toolchain line), not whatever Go
# this machine has: a newer local Go hides vulnerabilities the shipped binary has.
vuln:
	GOTOOLCHAIN=$$(awk '/^toolchain/ {print $$2}' go.mod) govulncheck ./...

# The workstation binary also builds for darwin: a Linux-only call must sit behind a build tag.
cross:
	GOOS=darwin GOARCH=arm64 go build ./...

check: lint test cover vuln cross

# The generator is its own module (D23): Temporal's source never enters tops' go.mod.
generate:
	@for v in $(CATALOG_VERSIONS); do	\
				src=.cache/temporal/v$$v;		\
				test -d $$src || git clone --quiet --depth 1 --branch v$$v -c advice.detachedHead=false https://github.com/temporalio/temporal $$src || exit 1;	\
				go -C tools/cataloggen run . -src $(CURDIR)/$$src -out $(CURDIR)/internal/catalog/catalog-$${v%.*}.json || exit 1;	\
	done

LAB_SECRETS := test/e2e/fleet/environments/lab/secrets.env
LAB_PG := docker compose --env-file $(LAB_SECRETS) -f test/e2e/postgres.compose.yaml

$(LAB_SECRETS):
	mkdir -p $(@D)
	(umask 077 && printf 'TOPS_PG_PASSWORD=%s\n' "$$(openssl rand -hex 24)" > $@)

lab-up: $(LAB_SECRETS)
	test/e2e/mirror.sh
	cp test/e2e/vpslab.override.yaml lab/compose.override.yaml
	$(MAKE) -C lab up
	$(LAB_PG) up -d --wait

# vps-pg and vps-mirror stay attached to the network, so they go first or the network cannot be removed.
lab-down: $(LAB_SECRETS)
	$(LAB_PG) down
	$(MAKE) -C lab down

# New nodes and host keys, database kept.
lab-renew:
	$(MAKE) lab-down
	$(MAKE) lab-up

# New nodes and empty database
lab-reset: $(LAB_SECRETS)
	$(LAB_PG) down --volumes
	$(MAKE) lab-renew

# T2 acceptance and on: the release binary against VPSLAB, from a reset lab (one cluster at a
# time). Writes e2e-report.json (go test -json) and e2e-report.txt (its output).
LAB ?= lab
e2e: build lab-reset
				go test -tags e2e -count=1 -timeout 60m -json ./test/e2e/ -args -lab=$(abspath $(LAB)) -tops=$(abspath bin/tops) > e2e-report.json;	\
				status=$$?; jq -rj 'select(.Action == "output") | .Output' e2e-report.json > e2e-report.txt; cat e2e-report.txt; exit $$status

clean:
	rm -rf bin coverage.out e2e-report.json e2e-report.txt
