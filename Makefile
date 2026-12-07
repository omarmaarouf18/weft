# weft — developer and release commands. See docs/WORKFLOW.md.
.PHONY: setup check ci commit push release release-dry-run kit-version test new-service up down tools worktree-new worktree-list worktree-remove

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

# Push the integration branch (owner, main worktree only).
push: setup
	@branch=$$(git rev-parse --abbrev-ref HEAD); \
	case "$$(git rev-parse --git-dir)" in */worktrees/*) echo "BLOCKED: push from the main worktree"; exit 1 ;; esac; \
	[ "$$branch" = "$(INTEGRATION_BRANCH)" ] || { echo "BLOCKED: make push only pushes $(INTEGRATION_BRANCH) (on $$branch)"; exit 1; }; \
	local=$$(git rev-parse HEAD); \
	git push origin $(INTEGRATION_BRANCH); \
	remote=$$(git ls-remote origin refs/heads/$(INTEGRATION_BRANCH) | awk '{print $$1}'); \
	if [ "$$local" = "$$remote" ]; then echo "$$local" > .last_push_verified; echo "PUSH_VERIFIED: $$local"; \
	else echo "PUSH_MISMATCH: local=$$local remote=$$remote"; exit 1; fi

# make release VERSION=v0.2.0 — fast-forward main to a green dev and tag it.
release: setup
	@bash scripts/release.sh "$(VERSION)"

# make kit-version VERSION=v1.0.0 [DRIVERS="redis"] — set the kit version the drivers require
# (placeholders always; named drivers raised; others kept at their lowest). docs/WORKFLOW.md.
kit-version:
	@bash scripts/kit-version.sh "$(VERSION)" $(DRIVERS)

# Rehearse a release in a throwaway clone with a local bare remote and prove
# a consumer can resolve every tag (add NO_CONSUMER=1 offline).
release-dry-run:
	@bash scripts/release-dry-run.sh $(if $(NO_CONSUMER),--no-consumer,)

test:
	@go test -race ./kit/... ./services/... ./examples/... ./tools/...

# make new-service NAME=billing
new-service:
	@[ -n "$(NAME)" ] || { echo "usage: make new-service NAME=<name>"; exit 1; }
	@go run ./tools/weft new service "$(NAME)"

up:
	@[ -f deploy/.env ] || cp deploy/.env.example deploy/.env
	docker compose -f deploy/docker-compose.yml --env-file deploy/.env up --build -d

down:
	docker compose -f deploy/docker-compose.yml --env-file deploy/.env down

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
