#!/usr/bin/env bash
#
# scripts/apply-rulesets.sh — idempotently apply GitHub rulesets from
# .github/rulesets/*.json using gh api, then create the 'release' environment.
#
# Requires admin access to the repository and a token with:
#   Contents: Read/Write, Administration: Read/Write, Workflows: Read.
# Run it once by the owner after the PR that adds the ruleset files is merged.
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

for ruleset_file in .github/rulesets/*.json; do
    [ -f "$ruleset_file" ] || continue
    name=$(jq -r .name "$ruleset_file")
    echo "Processing $name..."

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
        gh api --method PUT "repos/$REPO/rulesets/$existing_id" --input "$ruleset_file" >/dev/null
    else
        echo "  Creating new ruleset"
        gh api --method POST "repos/$REPO/rulesets" --input "$ruleset_file" >/dev/null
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

env_file=$(mktemp)
trap 'rm -f "$env_file"' EXIT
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
echo "NOTE: bypass_actors use RepositoryRole:Admin (actor_id 5)."
echo "For production prefer a dedicated GitHub App: use actor_type 'Integration'"
echo "and the App id, and push with an installation token (RELEASE_TOKEN)."
echo "Ensure the RELEASE_TOKEN secret holds a fine-grained PAT or App token with"
echo "Contents:Read/Write and Workflows:Read. RELEASE_TOKEN is needed for the"
echo "tag push to bypass the tag ruleset; release.yml itself is dispatched with"
echo "github.token and does not need it."
