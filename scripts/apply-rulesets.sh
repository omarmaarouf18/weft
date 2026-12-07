#!/usr/bin/env bash
#
# scripts/apply-rulesets.sh — idempotently apply GitHub rulesets from
# .github/rulesets/*.json using gh api. Requires admin access to the
# repository and a fine-grained PAT or GitHub App token with
# Administration:Read/Write. The token must be in RELEASE_TOKEN secret.
# Run once by the owner after merging the PR that adds the ruleset files.
#
# This script also creates the 'release' environment with omar as
# required reviewer for the release-stable.yml workflow.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

if ! command -v gh >/dev/null 2>&1; then
    echo "ERROR: gh CLI not found. Install it first."
    exit 1
fi

if ! gh auth status >/dev/null 2>&1; then
    echo "ERROR: gh not authenticated. Run 'gh auth login' first."
    exit 1
fi

REPO=$(gh repo view --json nameWithOwner -q .nameWithOwner)
echo "Applying rulesets to $REPO"

for ruleset_file in .github/rulesets/*.json; do
    [ -f "$ruleset_file" ] || continue
    name=$(jq -r .name "$ruleset_file")
    echo "Processing $name..."

    # Check if ruleset already exists
    existing_id=$(gh api "repos/$REPO/rulesets" --jq ".[] | select(.name == \"$name\") | .id" 2>/dev/null || true)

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

# Create 'release' environment with omar as required reviewer
echo ""
echo "Creating 'release' environment..."
gh api --method PUT "repos/$REPO/environments/release" \
  --field "wait_timer=0" \
  --field "reviewers=[{\"type\":\"User\",\"id\":\"$(gh api user --jq .id)\"}]" \
  --field "deployment_branch_policy=null" >/dev/null && echo "  'release' environment created with omar as reviewer" || echo "  Warning: could not create environment (may already exist)"

echo ""
echo "NOTE: The bypass actors use RepositoryRole:Admin (actor_id: 5)."
echo "For production with a GitHub App, replace actor_id with the App's ID and actor_type with 'Integration'."
echo "For a PAT, actor_id: 5 (Admin role) works but a dedicated App is preferred."
echo "Ensure RELEASE_TOKEN secret is set with a fine-grained PAT or GitHub App token"
echo "with Contents:Read/Write, Administration:Read/Write, and Workflows:Read."
