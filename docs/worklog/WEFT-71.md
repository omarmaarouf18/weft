# WEFT-71: release channels (stable `main`, beta `dev`, protected branches)

## Goal

Two channels: `main` carries stable `vX.Y.Z` releases only; `dev` is the beta channel
where every merge that passes CI can publish `vX.Y.Z-beta.N`, a GitHub prerelease and
`:beta` images. `dev` and `main` are protected by rulesets; `main` moves only by a
fast-forward from a stable release.

## What changed

### Beta publish (`ci.yml`)

- `publish-beta` runs after `gate` and `stack` on a push to `dev` (or `workflow_dispatch`).
- Version base: next minor of the newest stable `v1.x` tag; `v1.0.0` until one exists.
  `v0.x` tags are ignored.
- Next beta: highest `vX.Y.Z-beta.N` for that base + 1.
- Re-run guard: skips when any existing beta tag's `^{commit}^` equals `HEAD` (a beta
  release commit was already created for this commit).
- Live path (`DRY_RUN=false`): detach `HEAD`, run `scripts/kit-version.sh vX.Y.Z-beta.N`,
  commit with a bot identity, build every library module with `GOWORK=off`, tag the root
  and every library module, and push the tags in one `git push --atomic`.
- The tag push uses `RELEASE_TOKEN`, because tags pushed with `github.token` do not
  trigger other workflows. The token is set on the remote only in the push step; the
  checkout keeps `persist-credentials: false`.
- After the atomic push, the job dispatches `release.yml` with
  `gh workflow run release.yml -f tag=...` using `GH_TOKEN` (`github.token`, the job
  grants `actions: write`). This is required because GitHub skips push events when more
  than three tags are pushed at once, and a release pushes five.
- No release or image creation happens in `ci.yml`; the dispatched `release.yml` is the
  single release path.

### Images (`images.yml`)

- Reusable `on: workflow_call` with `tag` and `flavor` inputs (plus manual
  `workflow_dispatch`).
- Called only as a job: `release.yml` has `jobs.images.uses: ./.github/workflows/images.yml`
  with `needs: release`.
- Checks out the `tag` input, so a workflow_dispatch (whose `github.ref` is the default
  branch) still builds the release commit.
- `flavor: beta`: `:beta`, `:1.0.0-beta.N` (the `v` is stripped), `:sha-<short>`.
- `flavor: prerelease`: `:1.0.0-<pre>`, `:sha-<short>`.
- `flavor: stable`: `:1.0.0`, `:1.0`, `:latest` (provenance only for stable).
  `flavor: stable` is rejected if the tag contains `-`.
- `flavor: main`: `:sha-<short>` only.
- Inputs reach the shell through `env:`; `run:` blocks contain no `${{ }}` expressions.
- Fixed the malformed `labels:` expression and gave the `{{major}}.{{minor}}` semver rule
  an explicit `value=`.

### Release (`release.yml`)

- Triggered by `v*.*.*` tags and by `workflow_dispatch` with a `tag` input.
- Reads the tag from `env: TAG: ${{ inputs.tag || github.ref_name }}` and checks out that
  tag (`ref: ${{ env.TAG }}`), so a dispatch from the default branch releases the tag.
- Determines `beta` / `prerelease` / `stable` from the tag.
- Stable notes come from the matching `CHANGELOG.md` section; pre-release notes come from
  `## Unreleased` plus commits since the previous tag.
- Creates the GitHub release (prerelease flag for non-stable tags), then calls
  `images.yml` as a job with the computed tag and flavor.

### Stable release (`release-stable.yml`)

- Single `release` job in the `release` environment.
- Validates `vX.Y.Z` first, checks out `origin/dev`, then runs `bash scripts/gate.sh` in
  the same job so `scripts/release.sh` finds the stamp for the exact tree.
- Sets the remote URL with `RELEASE_TOKEN` only in the release step, then runs
  `scripts/release.sh`, which fast-forwards `main` and pushes `main` + all tags atomically.
- Then dispatches `release.yml` with `gh workflow run release.yml -f tag=...` using
  `GH_TOKEN` (`github.token`; the job grants `actions: write`), because the five-tag push
  does not produce a push event.
- No inline GitHub release or images: the dispatched `release.yml` is the single path.

### Rulesets and tooling

- `.github/rulesets/dev.json`: PR required, required checks `Gate` and
  `Stack smoke test`, no force push, no deletion. No `integration_id: 0`.
- `.github/rulesets/main.json`: PR rule, no force push, no deletion; the admin bypass actor
  allows the release fast-forward.
- `.github/rulesets/tags.json`: creation/update/deletion protected with the admin bypass.
- Bypass actors use `RepositoryRole:Admin` (`actor_id: 5`, `bypass_mode: "always"`).
- `scripts/apply-rulesets.sh`: `PUT` for existing rulesets, `POST` for new ones, and creates
  the `release` environment with `gh api --input` and
  `reviewers: [{type: "User", id: <owner id>}]`. It fails loudly: the ruleset list call is
  checked, and there is no `|| echo`.
- `.githooks/pre-push`: checks the pushed *remote* refs (`refs/heads/dev`,
  `refs/heads/main`), not the current branch. `refs/heads/main` is allowed only when
  `CORE_RELEASE=1` (set by `scripts/release.sh`).
- `Makefile`, `CONTRIBUTING.md` and the docs describe the PR flow for the protected `dev`.

## Verification actually run

```
$ make check
...
[timing] govulncheck 16.2s
== gitleaks
gitleaks: no secrets found
[timing] gitleaks 0.1s
== actionlint
[timing] actionlint 0.1s
== compose-validate
compose: OK
[timing] compose-validate 0.1s
[timing] total 51.6s
gate stamp written for tree 49f4b04363b1
GATE PASSED
```

```
$ actionlint .github/workflows/*.yml
(no output; exit 0)
```

```
$ for f in .github/rulesets/*.json; do jq empty "$f"; done
(valid JSON)
```

A throwaway git repository was used to exercise the version code:

```
== no tags          base=v1.0.0 beta=v1.0.0-beta.1 skip=false
== only v0.1.0      base=v1.0.0 beta=v1.0.0-beta.1 skip=false
== stable v1.2.0    base=v1.3.0 beta=v1.3.0-beta.1 skip=false
== re-run same HEAD skip=true
== new HEAD         base=v1.3.0 beta=v1.3.0-beta.3 skip=false
```

## Not verified

- A real beta publish, tag push, GitHub release and image build (needs the repository
  variable, `RELEASE_TOKEN`, and a fork or a real merge to `dev`).
- Applying the rulesets and creating the `release` environment with
  `scripts/apply-rulesets.sh` (needs admin access).
- That the explicit `gh workflow run release.yml -f tag=...` dispatch starts the release
  workflow and builds that tag (needs `actions: write` and `release.yml` on the default
  branch).
- A stable release under the actual rulesets.

## Owner steps

1. Review and merge the PR to `dev` (closes #71).
2. Leave `BETA_PUBLISH` unset/false for one dry run, inspect the job output, then set
   `BETA_PUBLISH=true`.
3. Create `RELEASE_TOKEN` (fine-grained PAT or GitHub App installation token) with
   `Contents: Read/Write` and `Workflows: Read`; the account/app must be a ruleset bypass
   actor.
   (Superseded: the workflows now mint a GitHub App installation token instead of reading
   `RELEASE_TOKEN`; follow "GitHub App" in docs/CI_CD_AND_HOOKS.md.)
4. Run `bash scripts/apply-rulesets.sh` to apply the rulesets and create the `release`
   environment with the owner as required reviewer.
5. Run `release-stable.yml` for the first stable tag; it creates `main` by fast-forward
   and dispatches `release.yml` for the release and images. `release.yml` must exist on the
   default branch for `gh workflow run` to find it.
