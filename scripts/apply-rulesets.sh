#!/usr/bin/env bash
#
# scripts/apply-rulesets.sh — idempotently apply GitHub rulesets from
# .github/rulesets/*.json using gh api, then create the 'release' environment.
#
# Requires admin access to the repository (an authenticated gh).
# Run it by the owner after the PR that adds the ruleset files is merged, and
# again whenever a ruleset file changes.
#
# WEFT_APP_ID (the numeric App ID from the GitHub App's settings page, not the
# Client ID) adds the weft GitHub App as a bypass actor to the main and tag
# rulesets, so the release workflows can fast-forward main and push tags with
# the App's installation token:
#   WEFT_APP_ID=1234567 bash scripts/apply-rulesets.sh
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

if ! command -v gh >/dev/null 2>&1; then
    echo "ERROR: gh CLI not found. Install it first." >&2
    exit 1
fi
if ! command -v jq >/dev/null 2>&1; then
    echo "ERROR: jq is required." >&2
    exit 1
fi
if ! gh auth status >/dev/null 2>&1; then
    echo "ERROR: gh is not authenticated. Run 'gh auth login' first." >&2
    exit 1
fi

REPO=$(gh repo view --json nameWithOwner -q .nameWithOwner)
echo "Applying rulesets to $REPO"

APP_ID="${WEFT_APP_ID:-}"
if [ -n "$APP_ID" ] && ! [[ "$APP_ID" =~ ^[0-9]+$ ]]; then
    echo "ERROR: WEFT_APP_ID must be the numeric App ID from the App's settings page" >&2
    exit 1
fi

work_dir=$(mktemp -d)
trap 'rm -rf "$work_dir"' EXIT

for ruleset_file in .github/rulesets/*.json; do
    [ -f "$ruleset_file" ] || continue
    name=$(jq -r .name "$ruleset_file")
    echo "Processing $name..."

    # The release workflows push main and tags as the GitHub App, so it must
    # bypass the main and tag rulesets (dev is only ever changed by pull request).
    payload="$ruleset_file"
    if [ -n "$APP_ID" ] && [ "$(basename "$ruleset_file")" != "dev.json" ]; then
        payload="$work_dir/$(basename "$ruleset_file")"
        jq --argjson id "$APP_ID" \
            '.bypass_actors += [{actor_id: $id, actor_type: "Integration", bypass_mode: "always"}]' \
            "$ruleset_file" >"$payload"
        echo "  Adding the GitHub App ($APP_ID) as a bypass actor"
    fi

    # PUT updates in place; POST creates. Both are idempotent in effect.
    # A failed list request must abort; an empty result only means the ruleset
    # does not exist yet.
    if ! existing_id=$(gh api --paginate "repos/$REPO/rulesets" \
        --jq ".[] | select(.name == \"$name\") | .id"); then
        echo "ERROR: could not list rulesets for $REPO (API error)" >&2
        exit 1
    fi

    if [ -n "$existing_id" ]; then
        echo "  Updating existing ruleset (ID: $existing_id)"
        gh api --method PUT "repos/$REPO/rulesets/$existing_id" --input "$payload" >/dev/null
    else
        echo "  Creating new ruleset"
        gh api --method POST "repos/$REPO/rulesets" --input "$payload" >/dev/null
    fi

    echo "  Done"
done

echo "All rulesets applied successfully"

# The stable release workflow uses the 'release' environment, which requires a
# review before its token can push main. Reviewer id 0 is rejected by the API,
# so resolve the repository owner's numeric id first.
echo ""
echo "Creating/updating the 'release' environment..."
owner_id=$(gh api "repos/$REPO" --jq .owner.id)
if [ -z "$owner_id" ] || [ "$owner_id" = "null" ]; then
    echo "ERROR: could not resolve the repository owner id" >&2
    exit 1
fi

env_file="$work_dir/environment.json"
cat >"$env_file" <<JSON
{
  "wait_timer": 0,
  "reviewers": [
    {
      "type": "User",
      "id": ${owner_id}
    }
  ]
}
JSON
gh api --method PUT "repos/$REPO/environments/release" --input "$env_file" >/dev/null
echo "  'release' environment requires review by the repository owner (id ${owner_id})"

echo ""
if [ -n "$APP_ID" ]; then
    echo "The weft GitHub App ($APP_ID) bypasses the main and tag rulesets (bypass_mode always)."
else
    echo "WARNING: WEFT_APP_ID is not set, so only repository admins bypass the main and tag"
    echo "rulesets. The release workflows push as the weft GitHub App and will be refused"
    echo "until you re-run this script with WEFT_APP_ID=<numeric App ID> (see"
    echo "docs/CI_CD_AND_HOOKS.md, GitHub App). Tags and main stay protected meanwhile."
fi
