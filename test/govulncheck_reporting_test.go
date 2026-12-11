package test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Replace the GitHub boundary so reporting tests cannot call the attestation
// service or mutate real issues. Any unexpected operation fails the test.
const govulncheckGitHubCLI = `#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$GH_CALLS"
case "$1 $2" in
  "issue list") exit 0 ;;
  "label list") printf 'security\ngovulncheck\nmain\nrelease\n' ;;
  "issue create")
    if [[ "$GH_FAIL_REPORT" == true ]]; then exit 1; fi
    while (( $# > 0 )); do
      if [[ "$1" == --body-file ]]; then cat "$2" >> "$GH_CALLS"; break; fi
      shift
    done ;;
  *) echo "Unexpected GitHub operation: $*" >&2; exit 99 ;;
esac
`

func TestGovulncheckReporting(t *testing.T) {
	for _, tool := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s required for govulncheck reporting tests", tool)
		}
	}
	script, err := filepath.Abs("../.github/scripts/report-govulncheck-results.sh")
	if err != nil {
		t.Fatal(err)
	}
	const clean = `{"branch":"main","outcome":"clean","reachable":"0"}`
	const vulnerable = `{"branch":"main","outcome":"vulnerable","reachable":"2"}`
	const scanError = `{"branch":"main","outcome":"error","reachable":"0"}`
	for _, tt := range []struct {
		name, expected, wantOutput, wantCalls     string
		results                                   []string
		missingOutput, failReport, wantFail, flat bool
	}{
		{name: "clean without attestation", results: []string{clean}},
		{name: "flat clean artifact", results: []string{clean}, flat: true},
		{name: "flat vulnerable artifact", results: []string{vulnerable}, flat: true, wantCalls: "2 reachable vulnerabilities on main"},
		{name: "multiple branches", expected: `["main","release"]`, results: []string{clean, `{"branch":"release","outcome":"clean","reachable":"0"}`}},
		{name: "reachable vulnerabilities", results: []string{vulnerable}, wantCalls: "2 reachable vulnerabilities on main"},
		{name: "incomplete scan", results: []string{scanError}, wantCalls: "scan failed on main"},
		{name: "setup failure without output", results: []string{scanError}, missingOutput: true, wantCalls: "No scan output was captured."},
		{name: "no artifacts", wantFail: true, wantOutput: "No govulncheck artifacts were found"},
		{name: "empty result", results: []string{""}, wantFail: true, wantOutput: "govulncheck result is empty"},
		{name: "malformed JSON", results: []string{"{"}, wantFail: true, wantOutput: "Malformed govulncheck result"},
		{name: "invalid schema", results: []string{`{"branch":"main","outcome":"clean","reachable":0}`}, wantFail: true, wantOutput: "Malformed govulncheck result"},
		{name: "unknown outcome", results: []string{`{"branch":"main","outcome":"unknown","reachable":"0"}`}, wantFail: true, wantOutput: "Unknown govulncheck outcome"},
		{name: "unexpected branch", results: []string{`{"branch":"other","outcome":"clean","reachable":"0"}`}, wantFail: true, wantOutput: "Unexpected govulncheck result"},
		{name: "duplicate branch", results: []string{clean, clean}, wantFail: true, wantOutput: "Duplicate govulncheck result"},
		{name: "missing expected branch", expected: `["main","release"]`, results: []string{clean}, wantFail: true, wantOutput: "No valid govulncheck result was found for expected branch 'release'"},
		{name: "clean without output", results: []string{clean}, missingOutput: true, wantFail: true, wantOutput: "govulncheck output is missing or empty"},
		{name: "vulnerable without output", results: []string{vulnerable}, missingOutput: true, wantFail: true, wantOutput: "govulncheck output is missing or empty"},
		{name: "reporting failure", results: []string{vulnerable}, failReport: true, wantFail: true, wantOutput: "Could not file the govulncheck issue"},
		{name: "empty branch set", expected: `[]`, wantFail: true, wantOutput: "Expected govulncheck branches must be a non-empty array"},
		{name: "invalid branch set", expected: `{}`, wantFail: true, wantOutput: "Expected govulncheck branches must be a non-empty array"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(path, content string, mode os.FileMode) {
				t.Helper()
				if err := os.WriteFile(path, []byte(content), mode); err != nil {
					t.Fatal(err)
				}
			}
			write(filepath.Join(dir, "gh"), govulncheckGitHubCLI, 0700)
			calls := filepath.Join(dir, "gh-calls.txt")
			write(calls, "", 0600)
			for i, result := range tt.results {
				artifact := filepath.Join(dir, "govuln-artifacts", fmt.Sprintf("govulncheck-results-%d", i))
				if tt.flat {
					artifact = filepath.Join(dir, "govuln-artifacts")
				}
				if err := os.MkdirAll(artifact, 0700); err != nil {
					t.Fatal(err)
				}
				write(filepath.Join(artifact, "scan-result.json"), result, 0600)
				if !tt.missingOutput {
					write(filepath.Join(artifact, "govulncheck-output.txt"), "scanner output\n", 0600)
				}
			}
			expected := tt.expected
			if expected == "" {
				expected = `["main"]`
			}
			cmd := exec.Command("bash", script)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"EXPECTED_BRANCHES="+expected, "GH_REPO=example/capi-tests", "SERVER_URL=https://github.com", "RUN_ID=123",
				"GH_CALLS="+calls, fmt.Sprintf("GH_FAIL_REPORT=%t", tt.failReport))
			output, err := cmd.CombinedOutput()
			if (err != nil) != tt.wantFail {
				t.Fatalf("reporting error = %v; want failure %t\n%s", err, tt.wantFail, output)
			}
			if !strings.Contains(string(output), tt.wantOutput) {
				t.Errorf("reporting output = %s; want %q", output, tt.wantOutput)
			}
			ghCalls, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(ghCalls), tt.wantCalls) {
				t.Errorf("GitHub calls = %s; want %q", ghCalls, tt.wantCalls)
			}
			if strings.Contains(string(ghCalls), "attestation") || strings.Contains(string(output), "Unexpected GitHub operation") {
				t.Fatalf("unexpected GitHub operation:\n%s\n%s", ghCalls, output)
			}
		})
	}
}

func TestGovulncheckGate(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash required for govulncheck gate tests")
	}
	data, err := os.ReadFile("../.github/workflows/security-govulncheck.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct{ Run string }
		}
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	steps := workflow.Jobs["go-vulnerability-check"].Steps
	if len(steps) != 1 || steps[0].Run == "" {
		t.Fatal("missing required govulncheck gate command")
	}
	for _, resolve := range []string{"success", "failure", "skipped", "cancelled"} {
		for _, scan := range []string{"success", "failure", "skipped", "cancelled"} {
			t.Run(resolve+"/"+scan, func(t *testing.T) {
				cmd := exec.Command("bash", "-e", "-c", steps[0].Run)
				cmd.Env = append(os.Environ(), "RESOLVE_RESULT="+resolve, "SCAN_RESULT="+scan)
				output, err := cmd.CombinedOutput()
				wantFail := resolve != "success" || scan != "success"
				if (err != nil) != wantFail {
					t.Fatalf("gate error = %v; want failure %t\n%s", err, wantFail, output)
				}
			})
		}
	}
}
