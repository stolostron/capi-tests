#!/usr/bin/env bash
set -euo pipefail
shopt -s nullglob

expected_json="${EXPECTED_BRANCHES:?EXPECTED_BRANCHES is required}"
if ! jq -e 'type == "array" and length > 0 and all(.[]; type == "string" and length > 0)' <<<"$expected_json" >/dev/null; then
  echo "::error::Expected govulncheck branches must be a non-empty array of branch names."
  exit 1
fi
repo="${GH_REPO:?GH_REPO is required}"
server_url="${SERVER_URL:?SERVER_URL is required}"
run_id="${RUN_ID:?RUN_ID is required}"
declare -A expected=()
declare -A seen=()
mapfile -t expected_branches < <(jq -r '.[]' <<<"$expected_json")
for branch in "${expected_branches[@]}"; do
  expected["$branch"]=1
done

report_failed=0
processed=0
fail() {
  echo "::error::$*"
  report_failed=1
}

ensure_label() {
  local label="$1" colour="$2" description="$3" labels
  if ! labels=$(gh label list --repo "$repo" --limit 1000 --json name --jq '.[].name'); then
    fail "Could not check whether the '$label' label exists."
    return 1
  fi
  if grep -Fxq -- "$label" <<<"$labels"; then
    return 0
  fi
  echo "Label '$label' is missing; creating it."
  if ! gh label create "$label" --repo "$repo" --color "$colour" --description "$description"; then
    fail "Could not create the '$label' label, so findings cannot be filed."
    return 1
  fi
}

result_files=()
if [[ -d govuln-artifacts ]]; then
  # A single artifact may be extracted directly into the destination, while
  # multiple artifacts are placed in separate subdirectories.
  mapfile -d '' -t result_files < <(find govuln-artifacts -maxdepth 2 -type f -name scan-result.json -print0)
fi

for result_file in "${result_files[@]}"; do
  processed=$((processed + 1))
  results_dir="${result_file%/scan-result.json}"
  if [[ ! -s "$result_file" ]]; then
    fail "govulncheck result is empty: $result_file."
    continue
  fi
  if ! jq -e 'type == "object" and (.branch | type == "string" and length > 0) and (.outcome | type == "string") and (.reachable | type == "string" and test("^[0-9]+$"))' "$result_file" >/dev/null; then
    fail "Malformed govulncheck result in $result_file."
    continue
  fi

  branch=$(jq -r '.branch // empty' "$result_file")
  outcome=$(jq -r '.outcome // empty' "$result_file")
  reachable=$(jq -r '.reachable // empty' "$result_file")
  if [[ -z "${expected[$branch]+present}" ]]; then
    fail "Unexpected govulncheck result for branch '$branch'."
    continue
  fi
  if [[ "$outcome" != clean && "$outcome" != vulnerable && "$outcome" != error ]]; then
    fail "Unknown govulncheck outcome '$outcome' for branch '$branch'."
    continue
  fi
  if [[ -n "${seen[$branch]+present}" ]]; then
    fail "Duplicate govulncheck result for branch '$branch'."
    continue
  fi
  # A failed setup may produce an error result without scanner output. Clean
  # and vulnerable results must include the output supporting that finding.
  if [[ "$outcome" != error && ! -s "$results_dir/govulncheck-output.txt" ]]; then
    fail "govulncheck output is missing or empty for branch '$branch'."
    continue
  fi
  seen["$branch"]=1

  existing_issue=$(gh issue list --repo "$repo" --state open --label security --label govulncheck --label "$branch" --limit 1 --json number --jq '.[0].number // empty') || {
    echo "::warning::Could not check for an existing govulncheck issue on '$branch'; a duplicate may be created."
    existing_issue=""
  }

  if [[ "$outcome" == clean ]]; then
    if [[ -n "$existing_issue" ]]; then
      gh issue comment "$existing_issue" --repo "$repo" --body \
        "✅ govulncheck is now clean on \`$branch\` as of [run $run_id]($server_url/$repo/actions/runs/$run_id). No reachable vulnerabilities remain. Safe to close once reviewed." \
        || fail "Could not comment on resolved govulncheck issue #$existing_issue for '$branch'."
    fi
    continue
  fi

  ensure_label security d93f0b "Security-related issue" || continue
  ensure_label govulncheck d93f0b "Reported by the Go vulnerability scanner" || continue
  ensure_label "$branch" ededed "Affects the $branch branch" || continue

  if [[ "$outcome" == vulnerable ]]; then
    title="🚨 [govulncheck] $reachable reachable vulnerabilities on $branch"
    heading="## 🚨 Reachable vulnerabilities: $reachable"
    context="govulncheck proves that the code reaches vulnerable symbols. Prioritize these findings ahead of dependency advisories that are not reachable."
  else
    title="⚠️ [govulncheck] scan failed on $branch"
    heading="## ⚠️ Scan did not complete"
    context="govulncheck exited without reporting a trustworthy result. This is a scan failure, not a vulnerability finding."
  fi

  {
    echo "$heading"
    echo
    echo "$context"
    echo
    echo "| Field | Value |"
    echo "|-------|-------|"
    echo "| **Scanner** | govulncheck |"
    echo "| **Branch** | \`$branch\` |"
    echo "| **Reachable vulnerabilities** | $reachable |"
    echo "| **Workflow run** | [${run_id}](${server_url}/${repo}/actions/runs/${run_id}) |"
    echo "| **Date** | $(date -u +"%Y-%m-%d %H:%M:%S UTC") |"
    echo
    echo "<details open>"
    echo "<summary><b>govulncheck output</b></summary>"
    echo
    echo '```'
    head -200 "$results_dir/govulncheck-output.txt" 2>/dev/null || echo "No scan output was captured."
    echo '```'
    echo
    echo "</details>"
    echo
    echo "Reproduce locally with \`go run golang.org/x/vuln/cmd/govulncheck@v1.1.4 ./...\`. See [vulnerability management](${server_url}/${repo}/blob/main/docs/VULNERABILITY-MANAGEMENT.md)."
    echo
    echo "*Automatically reported by the govulncheck workflow. When a later scan is clean, this issue will be updated for human review and can then be closed.*"
  } > issue_body.md

  if [[ -n "$existing_issue" ]]; then
    gh issue edit "$existing_issue" --repo "$repo" --title "$title" \
      || fail "Could not update the title on govulncheck issue #$existing_issue for '$branch'."
    gh issue comment "$existing_issue" --repo "$repo" --body-file issue_body.md \
      || fail "Could not update govulncheck issue #$existing_issue for '$branch'."
  else
    gh issue create --repo "$repo" --title "$title" --label security --label govulncheck --label "$branch" --body-file issue_body.md \
      || fail "Could not file the govulncheck issue for '$branch'."
  fi
done

for branch in "${expected_branches[@]}"; do
  if [[ -z "${seen[$branch]+present}" ]]; then
    fail "No valid govulncheck result was found for expected branch '$branch'."
  fi
done

if (( processed == 0 )); then
  fail "No govulncheck artifacts were found; this run proves nothing."
fi
if (( report_failed != 0 )); then
  echo "::error::govulncheck results could not all be reported. See the errors above."
  exit 1
fi
