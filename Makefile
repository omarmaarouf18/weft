# weft — developer and release commands. See docs/WORKFLOW.md.
.PHONY: setup check ci commit push release release-dry-run kit-version consumer-test api-check go-floor test fuzz mongo-test otlp-test new-service up up-mtls down tools worktree-new worktree-list worktree-remove

INTEGRATION_BRANCH := dev

setup:
	@git config core.hooksPath .githooks
	@echo "hooks: .githooks (pre-commit needs a make check stamp; pre-push runs the gate)"

# The full gate. A pass stamps the exact tree it checked; make commit needs it.
check: setup
	@bash scripts/gate.sh

ci: check

# make commit FILES="a b" MSG="feat(kit): ..."   (or MSG_FILE=path)
commit: setup
	@bash scripts/commit.sh

# Push the integration branch via PR (owner merges PRs to dev).
# dev is now protected; push via pull request:
#   1. Create a PR from your branch to dev
#   2. Wait for CI (Gate + Stack smoke test) to pass
#   3. Merge the PR (merge commit style)
#   4. Pull dev locally: git checkout dev && git pull origin dev
push: setup
	@echo "dev is now protected; push via pull request:"
	@echo "  1. Create a PR from your branch to dev"
	@echo "  2. Wait for CI (Gate + Stack smoke test) to pass"
	@echo "  3. Merge the PR (merge commit style)"
	@echo "  4. Pull dev locally: git checkout dev && git pull origin dev"
	@exit 1

# make release VERSION=v0.2.0 — use the release-stable.yml workflow instead.
# This target is kept for documentation; the actual stable release is now
# triggered manually via the "Release Stable" workflow in GitHub Actions.
release: setup
	@echo "Stable releases are now done via the 'Release Stable' workflow:"
	@echo "  1. Go to Actions -> Release Stable -> Run workflow"
	@echo "  2. Enter version (e.g., v1.0.0)"
	@echo "  3. The workflow runs checks, fast-forwards main, and pushes tags"
	@exit 1

# make kit-version VERSION=v1.0.0 [DRIVERS="redis"] — set the kit version the drivers require
# (placeholders always; named drivers raised; others kept at their lowest). docs/WORKFLOW.md.
kit-version:
	@bash scripts/kit-version.sh "$(VERSION)" $(DRIVERS)

# Rehearse a release in a throwaway clone with a local bare remote and prove
# a consumer can resolve every tag (add NO_CONSUMER=1 offline).
release-dry-run:
	@bash scripts/release-dry-run.sh $(if $(NO_CONSUMER),--no-consumer,)

# make consumer-test VERSION=v1.0.0 | make consumer-test REF=<commit> — clean-room
# consumer test: a fresh module outside the repo go-gets the library modules and
# builds a service (needs the network; docs/WORKFLOW.md, "Consumer test").
consumer-test:
	@[ -n "$(VERSION)$(REF)" ] || { echo "usage: make consumer-test VERSION=vX.Y.Z | make consumer-test REF=<commit|branch|tag>"; exit 1; }
	@bash scripts/consumer-test.sh $(if $(REF),--ref "$(REF)","$(VERSION)")

# make api-check [BASE=<ref>] — fail on a breaking change to the exported Go API of kit and the
# drivers compared with BASE (default: where this branch left origin/dev). What counts and how to
# allow an intended break: docs/COMPATIBILITY.md, section 7.
api-check:
	@bash scripts/api-check.sh $(if $(BASE),--base "$(BASE)",)

# make go-floor — build, vet and test kit and the drivers with the oldest supported Go
# (kit/go.mod's go directive), then cross-build them (docs/COMPATIBILITY.md, Supported platforms).
go-floor:
	@bash scripts/go-floor.sh

test:
	@go test -race ./kit/... ./services/... ./examples/... ./tools/...

# make fuzz [PKG=./kit/ws] [FUZZTIME=1m] — run every fuzz target, or those of one package,
# for FUZZTIME each (default 10s). docs/CI_CD_AND_HOOKS.md, "Fuzzing".
fuzz:
	@FUZZTIME="$(or $(FUZZTIME),10s)" bash scripts/fuzz.sh $(PKG)

# make outage-test — kill Redis, MongoDB and the token issuer under running components
# and check that they deny, then recover without a restart (docs/OPERATIONS.md,
# "Outage drills"). Needs a throwaway Redis and MongoDB: the Redis database in the URI is flushed.
#   TEST_REDIS_URI=redis://localhost:6379/15 TEST_MONGO_URI=mongodb://localhost:27017 make outage-test
outage-test:
	@[ -n "$$TEST_REDIS_URI" ] && [ -n "$$TEST_MONGO_URI" ] || { echo "set TEST_REDIS_URI and TEST_MONGO_URI (see docs/OPERATIONS.md, Outage drills)"; exit 1; }
	@go test -race -count=1 -run 'Outage' ./kit/auth/... ./drivers/redis/... ./drivers/mongo/... ./services/gateway/...

# make mongo-test — the tests of every module with MongoDB tests, against the server in
# TEST_MONGO_URI (throwaway: the tests create and drop databases). CI runs it on each
# supported MongoDB version (docs/COMPATIBILITY.md, Supported platforms).
#   TEST_MONGO_URI=mongodb://localhost:27017 make mongo-test
mongo-test:
	@bash scripts/mongo-test.sh

# make otlp-test — send a service's traces to a real OpenTelemetry collector (started in
# Docker by the script) and find them in its output. CI runs it.
otlp-test:
	@bash scripts/otlp-test.sh

# make new-service NAME=billing
new-service:
	@[ -n "$(NAME)" ] || { echo "usage: make new-service NAME=<name>"; exit 1; }
	@go run ./tools/weft new service "$(NAME)"

up:
	@[ -f deploy/.env ] || cp deploy/.env.example deploy/.env
	docker compose -f deploy/docker-compose.yml --env-file deploy/.env up --build -d

# The same stack with mutual TLS between services (throwaway certificates);
# check it with: MTLS=1 bash scripts/smoke.sh https://localhost:8080
up-mtls:
	@[ -f deploy/.env ] || cp deploy/.env.example deploy/.env
	@bash scripts/smoke-certs.sh
	docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.mtls.yml --env-file deploy/.env up --build -d

down:
	docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.mtls.yml --env-file deploy/.env down

tools:
	@bash scripts/install-tools.sh

# Agent worktrees: make worktree-new TASK=WEFT-12 SLUG=bus-metrics
worktree-new:
	@[ -n "$(TASK)" ] && [ -n "$(SLUG)" ] || { echo "usage: make worktree-new TASK=<ID> SLUG=<slug>"; exit 1; }
	@bash scripts/agent-worktree.sh new "$(TASK)" "$(SLUG)"

worktree-list:
	@git worktree list

worktree-remove:
	@[ -n "$(TASK)" ] || { echo "usage: make worktree-remove TASK=<ID>"; exit 1; }
	@bash scripts/agent-worktree.sh remove "$(TASK)"
