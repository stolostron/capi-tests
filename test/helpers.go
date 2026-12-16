package test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"
)

// capiClusterResource is the fully-qualified name of the CAPI Cluster resource.
// It must be used for all `kubectl get`/`kubectl delete` calls that target CAPI
// Cluster CRs so the query stays unambiguous even when another CRD registers a
// "Cluster" kind (e.g. clusters.submariner.io on ACM/MCE clusters). Using the
// bare "cluster" name resolves to the wrong CRD in those environments. See
// ARO-29248.
const capiClusterResource = "clusters.cluster.x-k8s.io"

// ClonedRepository represents information about a cloned git repository.
type ClonedRepository struct {
	URL    string // Repository URL (e.g., "https://github.com/RadekCap/cluster-api-installer")
	Branch string // Branch that was cloned (e.g., "ARO-ASO")
	Path   string // Local path where the repository was cloned
}

// clonedRepos stores information about all repositories cloned during tests.
// Access is protected by clonedReposMutex for thread safety.
var (
	clonedRepos      []ClonedRepository
	clonedReposMutex sync.Mutex
)

// RegisterClonedRepository records a cloned repository for tracking.
// This information is displayed in the final test output to show which
// repository versions were used during test execution.
func RegisterClonedRepository(url, branch, path string) {
	clonedReposMutex.Lock()
	defer clonedReposMutex.Unlock()

	// Check if already registered (avoid duplicates)
	for _, repo := range clonedRepos {
		if repo.URL == url && repo.Branch == branch {
			return
		}
	}

	clonedRepos = append(clonedRepos, ClonedRepository{
		URL:    url,
		Branch: branch,
		Path:   path,
	})
}

// GetClonedRepositories returns a copy of all registered cloned repositories.
func GetClonedRepositories() []ClonedRepository {
	clonedReposMutex.Lock()
	defer clonedReposMutex.Unlock()

	// Return a copy to avoid race conditions
	result := make([]ClonedRepository, len(clonedRepos))
	copy(result, clonedRepos)
	return result
}

// ClearClonedRepositories clears the list of cloned repositories.
// This is mainly useful for testing.
func ClearClonedRepositories() {
	clonedReposMutex.Lock()
	defer clonedReposMutex.Unlock()
	clonedRepos = nil
}

// CommandExists checks if a command is available in the system PATH
func CommandExists(cmd string) bool {
	_, err := exec.LookPath(cmd)
	return err == nil
}

// RunCommand executes a shell command and returns output and error.
// The command being executed is printed to TTY for immediate visibility.
func RunCommand(t *testing.T, name string, args ...string) (string, error) {
	t.Helper()

	// Build command string
	cmdStr := name
	if len(args) > 0 {
		cmdStr = fmt.Sprintf("%s %s", name, strings.Join(args, " "))
	}

	// Redact sensitive values before any logging
	safeCmdStr := redactCommand(cmdStr)

	// Print command being executed to TTY for immediate visibility
	PrintToTTY("Running: %s\n", safeCmdStr)

	// Also log to test output
	t.Logf("Executing command: %s", safeCmdStr)
	logCommandToFile(t.Name(), safeCmdStr)

	cmd := exec.Command(name, args...) // #nosec G204 G702 -- test helper designed to execute arbitrary commands for test orchestration
	output, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(output)), err
}

// RunCommandQuiet executes a shell command without printing it to TTY.
// Use this for repeated commands in loops where printing would clutter the output.
// The command is still logged to test output for debugging purposes.
func RunCommandQuiet(t *testing.T, name string, args ...string) (string, error) {
	t.Helper()

	// Build command string for logging
	cmdStr := name
	if len(args) > 0 {
		cmdStr = fmt.Sprintf("%s %s", name, strings.Join(args, " "))
	}

	// Redact sensitive values before logging
	safeCmdStr := redactCommand(cmdStr)

	// Only log to test output (not TTY)
	t.Logf("Executing command (quiet): %s", safeCmdStr)
	logCommandToFile(t.Name(), safeCmdStr)

	cmd := exec.Command(name, args...) // #nosec G204 G702 -- test helper designed to execute arbitrary commands for test orchestration
	output, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(output)), err
}

// RunCommandWithStdin executes a command with sensitive input provided via stdin.
// This prevents the input from appearing in process listings (ps aux).
// Use this for commands that accept sensitive data like passwords or tokens.
//
// The stdin parameter is written to the command's stdin before execution.
// The command string is logged (without the stdin content) to the test output.
//
// Example:
//
//	output, err := RunCommandWithStdin(t, password, "oc", "login", apiURL, "--username=admin")
func RunCommandWithStdin(t *testing.T, stdin string, name string, args ...string) (string, error) {
	t.Helper()

	// Build command string for logging (without stdin content)
	cmdStr := name
	if len(args) > 0 {
		cmdStr = fmt.Sprintf("%s %s", name, strings.Join(args, " "))
	}

	// Log command (stdin is not logged for security)
	t.Logf("Executing command with stdin: %s", cmdStr)
	logCommandToFile(t.Name(), cmdStr+" (with stdin)")

	cmd := exec.Command(name, args...) // #nosec G204 G702 -- test helper designed to execute arbitrary commands for test orchestration

	// Provide stdin
	cmd.Stdin = strings.NewReader(stdin)

	output, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(output)), err
}

// openTTY attempts to open /dev/tty for unbuffered output.
// Returns the file handle and a boolean indicating whether it should be closed.
// Falls back to os.Stderr if /dev/tty is unavailable (e.g., Windows, CI, or non-interactive).
func openTTY() (*os.File, bool) {
	tty, err := os.OpenFile("/dev/tty", os.O_WRONLY, 0)
	if err != nil {
		// Fallback to stderr if /dev/tty unavailable (Windows, CI, etc.)
		return os.Stderr, false
	}
	return tty, true
}

// RunCommandWithStreaming executes a shell command and streams output in real-time.
// This is useful for long-running commands where users need to see progress.
// Returns the complete output and any error that occurred.
//
// This function bypasses test framework buffering by writing directly to /dev/tty,
// ensuring output appears immediately even when run through gotestsum or go test.
func RunCommandWithStreaming(t *testing.T, name string, args ...string) (string, error) {
	t.Helper()

	// Print command being executed
	cmdStr := name
	if len(args) > 0 {
		cmdStr = fmt.Sprintf("%s %s", name, strings.Join(args, " "))
	}

	// Open TTY for unbuffered output (bypasses test framework buffering)
	tty, shouldClose := openTTY()
	if shouldClose {
		defer func() {
			if err := tty.Close(); err != nil {
				t.Logf("Warning: failed to close /dev/tty: %v", err)
			}
		}()
	}

	// Redact sensitive values before any logging
	safeCmdStr := redactCommand(cmdStr)
	_, _ = fmt.Fprintf(tty, "Running (streaming): %s\n", safeCmdStr)
	t.Logf("Executing command (streaming): %s", safeCmdStr)
	logCommandToFile(t.Name(), safeCmdStr)

	cmd := exec.Command(name, args...) // #nosec G204 G702 -- test helper designed to execute arbitrary commands for test orchestration

	// Create pipes for stdout and stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("failed to create stdout pipe: %w", err)
	}

	stderr, err := cmd.StderrPipe()
	if err != nil {
		return "", fmt.Errorf("failed to create stderr pipe: %w", err)
	}

	// Start the command
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("failed to start command: %w", err)
	}

	// Buffer to collect all output with mutex for thread-safety
	var outputBuilder strings.Builder
	var mu sync.Mutex

	// Stream output in real-time
	// Buffered channel prevents goroutine leaks if cmd.Wait() returns early
	done := make(chan bool, 2)

	go func() {
		buf := make([]byte, 1024)
		for {
			n, err := stdout.Read(buf)
			if n > 0 {
				chunk := string(buf[:n])

				// Thread-safe write to output builder
				mu.Lock()
				outputBuilder.WriteString(chunk)
				mu.Unlock()

				// Write to TTY for immediate visibility (best-effort, errors logged)
				if _, writeErr := tty.Write([]byte(chunk)); writeErr != nil {
					t.Logf("Warning: failed to write stdout to tty: %v", writeErr)
				}
			}
			if err != nil {
				break
			}
		}
		done <- true
	}()

	go func() {
		buf := make([]byte, 1024)
		for {
			n, err := stderr.Read(buf)
			if n > 0 {
				chunk := string(buf[:n])

				// Thread-safe write to output builder
				mu.Lock()
				outputBuilder.WriteString(chunk)
				mu.Unlock()

				// Write to TTY for immediate visibility (best-effort, errors logged)
				if _, writeErr := tty.Write([]byte(chunk)); writeErr != nil {
					t.Logf("Warning: failed to write stderr to tty: %v", writeErr)
				}
			}
			if err != nil {
				break
			}
		}
		done <- true
	}()

	// Wait for both readers to finish
	<-done
	<-done

	// Wait for command to complete
	cmdErr := cmd.Wait()

	// Thread-safe read of final output
	mu.Lock()
	output := strings.TrimSpace(outputBuilder.String())
	mu.Unlock()

	return output, cmdErr
}

// commandLogDir caches the resolved results directory for command logging.
// commandLogOnce ensures the directory is resolved only once per test run.
// commandLogSeen tracks entries already written to deduplicate polling loop commands.
var (
	commandLogDir  string
	commandLogOnce sync.Once
	commandLogSeen map[string]bool
	commandLogMu   sync.Mutex
)

// sensitiveKeyPattern matches JSON key-value pairs containing known secret fields.
// Built dynamically from InfraProvider.SensitiveKeyNames() so config.go remains
// the single source of truth for which fields are sensitive.
var sensitiveKeyPattern = func() *regexp.Regexp {
	keys := append(
		NewAzureProvider("").SensitiveKeyNames(),
		NewAWSProvider("").SensitiveKeyNames()...,
	)
	return regexp.MustCompile(
		`"(` + strings.Join(keys, "|") + `)"\s*:\s*"[^"]*"`)
}()

// sensitiveFlags lists CLI flags whose next argument contains a secret value.
// These are matched positionally: if a token matches one of these flags, the
// following token is redacted.
var sensitiveFlags = map[string]bool{
	"--password":      true,
	"--client-secret": true,
}

// sensitiveEnvKeys lists env-var names that should be redacted in KEY=value args.
var sensitiveEnvKeys = func() map[string]bool {
	keys := append(
		NewAzureProvider("").SensitiveKeyNames(),
		NewAWSProvider("").SensitiveKeyNames()...,
	)
	m := make(map[string]bool, len(keys))
	for _, k := range keys {
		m[k] = true
	}
	return m
}()

// redactCommand scrubs known sensitive values from a command string before logging.
// It performs two passes:
//  1. Arg-level: redacts values after known secret flags (-p, --password, --client-secret)
//     and KEY=value assignments where KEY is a known sensitive env var.
//  2. JSON-level: redacts "sensitiveKey":"value" patterns in JSON payloads.
//
// This is a defense-in-depth measure — callers should avoid putting secrets in
// command arguments in the first place (e.g., use --patch-file instead of -p).
func redactCommand(cmdStr string) string {
	// Pass 1: redact flag values and env assignments at the arg level
	tokens := strings.Fields(cmdStr)
	redactNext := false
	// Detect "az login" context where -p means --password (not --patch like in kubectl)
	isAzLogin := len(tokens) >= 2 && tokens[0] == "az" && tokens[1] == "login"
	for i, tok := range tokens {
		if redactNext {
			tokens[i] = "***REDACTED***"
			redactNext = false
			continue
		}
		if sensitiveFlags[tok] || (isAzLogin && tok == "-p") {
			redactNext = true
			continue
		}
		// Handle --flag=value forms
		for flag := range sensitiveFlags {
			if strings.HasPrefix(tok, flag+"=") {
				tokens[i] = flag + "=***REDACTED***"
				break
			}
		}
		if isAzLogin && strings.HasPrefix(tok, "-p=") {
			tokens[i] = "-p=***REDACTED***"
			continue
		}
		// Handle KEY=value env-style assignments
		if eqIdx := strings.Index(tok, "="); eqIdx > 0 {
			key := tok[:eqIdx]
			if sensitiveEnvKeys[key] {
				tokens[i] = key + "=***REDACTED***"
			}
		}
	}
	result := strings.Join(tokens, " ")

	// Pass 2: redact JSON key-value pairs
	return sensitiveKeyPattern.ReplaceAllStringFunc(result, func(match string) string {
		idx := strings.Index(match, ":")
		if idx < 0 {
			return match
		}
		return match[:idx] + `:"***REDACTED***"`
	})
}

// resolveCommandLogDir returns the results directory path for command logging.
func resolveCommandLogDir() string {
	if dir := os.Getenv("TEST_RESULTS_DIR"); dir != "" {
		return filepath.Clean(dir)
	}
	return GetResultsDir()
}

// logCommandToFile appends a command entry to commands.log in the results directory.
// Duplicate entries (same test name and command) are skipped to avoid polluting
// the log with repeated polling commands.
// Silently no-ops if the results directory is unavailable.
func logCommandToFile(testName, cmdStr string) {
	commandLogOnce.Do(func() {
		commandLogDir = resolveCommandLogDir()
		commandLogSeen = make(map[string]bool)
	})
	if commandLogDir == "" {
		return
	}

	entry := fmt.Sprintf("%s: %s", testName, cmdStr)

	commandLogMu.Lock()
	if commandLogSeen[entry] {
		commandLogMu.Unlock()
		return
	}
	commandLogSeen[entry] = true
	commandLogMu.Unlock()

	logPath := filepath.Join(commandLogDir, "commands.log")

	// #nosec G304 -- path constructed from results directory and fixed filename
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()

	_, _ = fmt.Fprintf(f, "%s\n", entry)
}

// SetEnvVar sets an environment variable for testing
func SetEnvVar(t *testing.T, key, value string) {
	t.Helper()
	oldValue := os.Getenv(key)
	if err := os.Setenv(key, value); err != nil {
		t.Fatalf("Failed to set environment variable %s: %v", key, err)
	}
	t.Cleanup(func() {
		if oldValue == "" {
			if err := os.Unsetenv(key); err != nil {
				t.Logf("Warning: failed to unset environment variable %s: %v", key, err)
			}
		} else {
			if err := os.Setenv(key, oldValue); err != nil {
				t.Logf("Warning: failed to restore environment variable %s: %v", key, err)
			}
		}
	})
}

// SetupKubeconfig sets KUBECONFIG when tests use an external management cluster.
func SetupKubeconfig(t *testing.T, config *TestConfig) {
	t.Helper()
	if config.IsExternalCluster() {
		SetEnvVar(t, "KUBECONFIG", config.UseKubeconfig)
	}
}

// FileExists checks if a file exists at the given path
func FileExists(path string) bool {
	_, err := os.Stat(path) // #nosec G703 -- test helper only checks existence, no file content read
	return err == nil
}

// DirExists checks if a directory exists at the given path
func DirExists(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return info.IsDir()
}

// GetEnvOrDefault returns environment variable value or default
func GetEnvOrDefault(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

// ExtractCurrentContext reads the current-context from a kubeconfig file.
// Returns the context name or empty string if extraction fails.
func ExtractCurrentContext(kubeconfigPath string) string {
	output, err := exec.Command("kubectl", "config", "current-context", // #nosec G204 -- kubeconfigPath is from trusted test configuration
		"--kubeconfig", kubeconfigPath).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

// PrintTestHeader prints a clear test identification header to both terminal and test log.
// This helps users understand which test is running and what it does.
func PrintTestHeader(t *testing.T, testName, description string) {
	t.Helper()

	// Use openTTY helper for unbuffered output
	tty, shouldClose := openTTY()
	if shouldClose {
		defer func() {
			if err := tty.Close(); err != nil {
				t.Logf("Warning: failed to close /dev/tty: %v", err)
			}
		}()
	}

	// Print to terminal
	_, _ = fmt.Fprintf(tty, "\n=== RUN: %s ===\n", testName)
	_, _ = fmt.Fprintf(tty, "    %s\n\n", description)

	// Also log to test output
	t.Logf("=== RUN: %s ===", testName)
	t.Logf("    %s", description)
}

// PrintToTTY writes a message directly to the terminal (TTY), bypassing all
// buffering including test framework and gotestsum buffering. This ensures
// immediate visibility of output during test execution.
func PrintToTTY(format string, args ...interface{}) {
	tty, shouldClose := openTTY()
	if shouldClose {
		defer func() {
			if err := tty.Close(); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to close /dev/tty: %v\n", err)
			}
		}()
	}
	_, _ = fmt.Fprintf(tty, format, args...)
}

// ReportProgress prints progress information to TTY for real-time visibility
// and to test log for test output. This helper ensures consistent progress
// reporting across all deployment tests.
func ReportProgress(t *testing.T, iteration int, elapsed, remaining, timeout time.Duration) {
	t.Helper()
	percentage := int((float64(elapsed) / float64(timeout)) * 100)

	// Print to TTY for real-time visibility (bypasses all buffering)
	PrintToTTY("[%d] ⏳ Waiting... | Elapsed: %v | Remaining: %v | Progress: %d%%\n",
		iteration,
		elapsed.Round(time.Second),
		remaining.Round(time.Second),
		percentage)
	PrintToTTY("─────────────────────────────────────────────────────────────────────────\n")

	// Also log to test output
	t.Logf("Waiting iteration %d (elapsed: %v, remaining: %v, %d%%)",
		iteration, elapsed.Round(time.Second), remaining.Round(time.Second), percentage)
}

// StatusSnapshot remembers the last detailed status block printed per key so
// polling loops can print the multi-line block only when it changes, while
// continuing to print the concise progress heartbeat every cycle.
type StatusSnapshot struct {
	last map[string]string
}

// NewStatusSnapshot creates an empty StatusSnapshot.
func NewStatusSnapshot() *StatusSnapshot {
	return &StatusSnapshot{last: make(map[string]string)}
}

// Changed reports whether text differs from the last value recorded for key
// (the first call for a key always reports true) and records text as the new snapshot.
func (s *StatusSnapshot) Changed(key, text string) bool {
	if prev, ok := s.last[key]; ok && prev == text {
		return false
	}
	s.last[key] = text
	return true
}

// IsKubectlApplySuccess checks if kubectl apply output indicates success.
// kubectl apply may return non-zero exit codes even when operations succeed,
// particularly when resources are "unchanged".
func IsKubectlApplySuccess(output string) bool {
	// Error indicators in kubectl output
	errorKeywords := []string{
		"error", "failed", "invalid", "unable to", "warning", "forbidden", "unauthorized", "not found",
	}

	lowerOutput := strings.ToLower(output)

	// Check for error keywords
	for _, keyword := range errorKeywords {
		if strings.Contains(lowerOutput, keyword) {
			return false
		}
	}

	// Check for success indicators to ensure operation actually completed
	// kubectl apply outputs "created", "configured", "unchanged" for success
	successKeywords := []string{"created", "configured", "unchanged"}
	for _, keyword := range successKeywords {
		if strings.Contains(lowerOutput, keyword) {
			return true
		}
	}

	// If output has no errors but also no success indicators, it's likely empty or unexpected
	// Return false to be conservative
	return false
}

// ExtractClusterNameFromYAML extracts the cluster name from a multi-document YAML file.
// It looks for a document with kind: Cluster (cluster.x-k8s.io/v1beta2) and returns
// its metadata.name field. This is used to get the actual provisioned cluster name
// from the generated cluster YAML file, which may differ from WORKLOAD_CLUSTER_NAME.
//
// Example YAML:
//
//	---
//	apiVersion: cluster.x-k8s.io/v1beta2
//	kind: Cluster
//	metadata:
//	  name: mveber-stage
//	  namespace: default
//
// Returns the cluster name or an error if not found.
func ExtractClusterNameFromYAML(filePath string) (string, error) {
	// Check if file exists
	if _, err := os.Stat(filePath); err != nil {
		return "", fmt.Errorf("file not accessible: %w", err)
	}

	// Read file contents
	// #nosec G304 - filePath comes from test configuration
	data, err := os.ReadFile(filePath)
	if err != nil {
		return "", fmt.Errorf("failed to read file: %w", err)
	}

	// Split by document separator and parse each document
	docs := strings.Split(string(data), "---")
	for _, doc := range docs {
		doc = strings.TrimSpace(doc)
		if doc == "" {
			continue
		}

		// Parse the YAML document
		var content map[string]interface{}
		if err := yaml.Unmarshal([]byte(doc), &content); err != nil {
			// Skip documents that don't parse as objects
			continue
		}

		// Check if this is a Cluster resource
		kind, ok := content["kind"].(string)
		if !ok || kind != "Cluster" {
			continue
		}

		// Verify it's the CAPI Cluster type (cluster.x-k8s.io)
		apiVersion, ok := content["apiVersion"].(string)
		if !ok || !strings.HasPrefix(apiVersion, "cluster.x-k8s.io/") {
			continue
		}

		// Extract metadata.name
		metadata, ok := content["metadata"].(map[string]interface{})
		if !ok {
			continue
		}

		name, ok := metadata["name"].(string)
		if !ok || name == "" {
			continue
		}

		return name, nil
	}

	return "", fmt.Errorf("no Cluster resource found in %s", filePath)
}

// ExtractControlPlaneRefFromYAML extracts the control plane reference name from the Cluster resource.
// It reads the Cluster resource's spec.controlPlaneRef.name field, which works for both
// ARO (AROControlPlane) and ROSA (ROSAControlPlane).
func ExtractControlPlaneRefFromYAML(filePath string) (string, error) {
	if _, err := os.Stat(filePath); err != nil {
		return "", fmt.Errorf("file not accessible: %w", err)
	}

	// #nosec G304 - filePath comes from test configuration
	data, err := os.ReadFile(filePath)
	if err != nil {
		return "", fmt.Errorf("failed to read file: %w", err)
	}

	docs := strings.Split(string(data), "---")
	for _, doc := range docs {
		doc = strings.TrimSpace(doc)
		if doc == "" {
			continue
		}

		var content map[string]interface{}
		if err := yaml.Unmarshal([]byte(doc), &content); err != nil {
			continue
		}

		// Check if this is a Cluster resource
		kind, ok := content["kind"].(string)
		if !ok || kind != "Cluster" {
			continue
		}

		// Verify it's the CAPI Cluster type
		apiVersion, ok := content["apiVersion"].(string)
		if !ok || !strings.HasPrefix(apiVersion, "cluster.x-k8s.io/") {
			continue
		}

		// Extract spec.controlPlaneRef.name
		spec, ok := content["spec"].(map[string]interface{})
		if !ok {
			continue
		}

		controlPlaneRef, ok := spec["controlPlaneRef"].(map[string]interface{})
		if !ok {
			continue
		}

		name, ok := controlPlaneRef["name"].(string)
		if !ok || name == "" {
			continue
		}

		return name, nil
	}

	return "", fmt.Errorf("no Cluster resource with controlPlaneRef found in %s", filePath)
}

// ExtractAROControlPlaneNameFromYAML extracts the AROControlPlane resource name from a YAML file.
// It looks for a resource with kind "AROControlPlane" and apiVersion starting with
// "controlplane.cluster.x-k8s.io/" and returns its metadata.name.
// DEPRECATED: Use ExtractControlPlaneRefFromYAML instead which works for both ARO and ROSA.
func ExtractAROControlPlaneNameFromYAML(filePath string) (string, error) {
	if _, err := os.Stat(filePath); err != nil {
		return "", fmt.Errorf("file not accessible: %w", err)
	}

	// #nosec G304 - filePath comes from test configuration
	data, err := os.ReadFile(filePath)
	if err != nil {
		return "", fmt.Errorf("failed to read file: %w", err)
	}

	docs := strings.Split(string(data), "---")
	for _, doc := range docs {
		doc = strings.TrimSpace(doc)
		if doc == "" {
			continue
		}

		var content map[string]interface{}
		if err := yaml.Unmarshal([]byte(doc), &content); err != nil {
			continue
		}

		kind, ok := content["kind"].(string)
		if !ok || kind != "AROControlPlane" {
			continue
		}

		apiVersion, ok := content["apiVersion"].(string)
		if !ok || !strings.HasPrefix(apiVersion, "controlplane.cluster.x-k8s.io/") {
			continue
		}

		metadata, ok := content["metadata"].(map[string]interface{})
		if !ok {
			continue
		}

		name, ok := metadata["name"].(string)
		if !ok || name == "" {
			continue
		}

		return name, nil
	}

	return "", fmt.Errorf("no AROControlPlane resource found in %s", filePath)
}

// ExtractMachinePoolNameFromYAML extracts the MachinePool resource name from a YAML file.
// It looks for a resource with kind "MachinePool" and apiVersion starting with
// "cluster.x-k8s.io/" and returns its metadata.name.
func ExtractMachinePoolNameFromYAML(filePath string) (string, error) {
	if _, err := os.Stat(filePath); err != nil {
		return "", fmt.Errorf("file not accessible: %w", err)
	}

	// #nosec G304 - filePath comes from test configuration
	data, err := os.ReadFile(filePath)
	if err != nil {
		return "", fmt.Errorf("failed to read file: %w", err)
	}

	docs := strings.Split(string(data), "---")
	for _, doc := range docs {
		doc = strings.TrimSpace(doc)
		if doc == "" {
			continue
		}

		var content map[string]interface{}
		if err := yaml.Unmarshal([]byte(doc), &content); err != nil {
			continue
		}

		kind, ok := content["kind"].(string)
		if !ok || kind != "MachinePool" {
			continue
		}

		apiVersion, ok := content["apiVersion"].(string)
		if !ok || !strings.HasPrefix(apiVersion, "cluster.x-k8s.io/") {
			continue
		}

		metadata, ok := content["metadata"].(map[string]interface{})
		if !ok {
			continue
		}

		name, ok := metadata["name"].(string)
		if !ok || name == "" {
			continue
		}

		return name, nil
	}

	return "", fmt.Errorf("no MachinePool resource found in %s", filePath)
}

// ExtractResourceGroupNameFromYAML extracts the Azure ResourceGroup name from a
// multi-document YAML file.
func ExtractResourceGroupNameFromYAML(filePath string) (string, error) {
	if _, err := os.Stat(filePath); err != nil {
		return "", fmt.Errorf("file not accessible: %w", err)
	}

	// #nosec G304 - filePath comes from test configuration
	data, err := os.ReadFile(filePath)
	if err != nil {
		return "", fmt.Errorf("failed to read file: %w", err)
	}

	docs := strings.Split(string(data), "---")
	for _, doc := range docs {
		doc = strings.TrimSpace(doc)
		if doc == "" {
			continue
		}

		var content map[string]interface{}
		if err := yaml.Unmarshal([]byte(doc), &content); err != nil {
			continue
		}

		if name, ok := findResourceGroupName(content); ok {
			return name, nil
		}
	}

	return "", fmt.Errorf("no Azure ResourceGroup resource found in %s", filePath)
}

// LogGeneratedResourceGroup reports the ResourceGroup found in a generated
// manifest. This is diagnostic-only: a parser failure must not turn successful
// YAML generation into a deployment failure.
func LogGeneratedResourceGroup(t *testing.T, plannedName, filePath string) {
	t.Helper()

	generatedName, err := ExtractResourceGroupNameFromYAML(filePath)
	if err != nil {
		t.Logf("Warning: unable to inspect generated ResourceGroup in %s: %v", filePath, err)
		return
	}
	if plannedName == "" {
		t.Logf("Generated ResourceGroup: %s", generatedName)
		return
	}
	t.Logf("ResourceGroup identity: planned=%s, manifest=%s", plannedName, generatedName)
}

func findResourceGroupName(value interface{}) (string, bool) {
	switch current := value.(type) {
	case map[string]interface{}:
		if current["kind"] == "ResourceGroup" {
			metadata, ok := current["metadata"].(map[string]interface{})
			if !ok {
				return "", false
			}

			name, ok := metadata["name"].(string)
			return name, ok && name != ""
		}

		for _, nested := range current {
			if name, ok := findResourceGroupName(nested); ok {
				return name, true
			}
		}
	case []interface{}:
		for _, nested := range current {
			if name, ok := findResourceGroupName(nested); ok {
				return name, true
			}
		}
	}

	return "", false
}

// ValidateGeneratedResourceGroupName verifies that the generated manifest uses
// the same resource group as the test configuration.
func ValidateGeneratedResourceGroupName(configuredName, generatedName string) error {
	if configuredName != generatedName {
		return fmt.Errorf("configured resource group %q differs from generated resource group %q", configuredName, generatedName)
	}
	return nil
}

// ValidateGeneratedResourceGroupFile verifies the ResourceGroup in a generated
// manifest against the configured Azure resource group.
func ValidateGeneratedResourceGroupFile(configuredName, filePath string) error {
	generatedName, err := ExtractResourceGroupNameFromYAML(filePath)
	if err != nil {
		return err
	}
	return ValidateGeneratedResourceGroupName(configuredName, generatedName)
}

// CheckYAMLConfigMatch verifies that existing YAML files match the current configuration.
// It extracts the cluster name from the cluster YAML file and compares it with the expected
// cluster name prefix. This is used to detect configuration mismatches that would cause
// the test to use stale YAML files with outdated values.
//
// Returns:
//   - matches: true if the existing YAML matches the expected prefix, false otherwise
//   - existingPrefix: the cluster name extracted from the existing YAML file
//
// If the file doesn't exist or cannot be parsed, returns (false, "") to trigger regeneration.
func CheckYAMLConfigMatch(t *testing.T, clusterYAMLPath, expectedPrefix string) (matches bool, existingPrefix string) {
	t.Helper()

	// Extract cluster name from existing cluster YAML
	clusterName, err := ExtractClusterNameFromYAML(clusterYAMLPath)
	if err != nil {
		// File doesn't exist or can't be parsed - needs regeneration
		t.Logf("Could not extract cluster name from %s: %v", clusterYAMLPath, err)
		return false, ""
	}

	// Compare the extracted cluster name with expected prefix
	// The cluster name should match the ClusterNamePrefix (e.g., "rcapu-stage")
	if clusterName == expectedPrefix {
		return true, clusterName
	}

	return false, clusterName
}

// ControlPlaneCondition represents a condition from any control plane (ARO, ROSA, etc.)
type ControlPlaneCondition struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// WaitingPattern defines a pattern to detect waiting states that may appear as failures.
type WaitingPattern struct {
	Pattern     string // Substring to match in the message
	Description string // User-friendly description of what is being waited for
}

// waitingPatterns defines known patterns where ReconciliationFailed or similar reasons
// actually indicate a waiting/pending state rather than an actual failure.
// These patterns are matched against the condition's Message field.
var waitingPatterns = []WaitingPattern{
	{Pattern: "requires at least one ready machine pool", Description: "Waiting for machine pool"},
	{Pattern: "waiting for", Description: "Waiting for dependency"},
	{Pattern: "will be requeued", Description: "Waiting (will retry)"},
	{Pattern: "not found", Description: "Waiting for resource creation"},
	{Pattern: "could not find", Description: "Waiting for resource creation"},
	{Pattern: "is not ready", Description: "Waiting for dependency"},
	{Pattern: "not yet available", Description: "Waiting for availability"},
	{Pattern: "still being created", Description: "Waiting for creation"},
	{Pattern: "still provisioning", Description: "Waiting for provisioning"},
}

// isWaitingCondition checks if a condition with False status and a failure-like reason
// is actually just waiting for something. Returns true and a description if it's a waiting state.
func isWaitingCondition(cond ControlPlaneCondition) (bool, string) {
	// Only check conditions that appear to be failures
	if cond.Status != "False" {
		return false, ""
	}

	// Check if the message contains any known waiting patterns
	messageLower := strings.ToLower(cond.Message)
	for _, wp := range waitingPatterns {
		if strings.Contains(messageLower, strings.ToLower(wp.Pattern)) {
			return true, wp.Description
		}
	}

	return false, ""
}

// permanentFailureReasons lists Reason values where the controller has given up (will not retry).
var permanentFailureReasons = []string{
	"Failed",
}

// isPermanentFailure checks if a condition indicates a permanent, non-recoverable failure.
// Returns true and a description if Status=False with a terminal reason that isn't a waiting state.
func isPermanentFailure(cond ControlPlaneCondition) (bool, string) {
	if cond.Status != "False" {
		return false, ""
	}

	reasonMatches := false
	for _, reason := range permanentFailureReasons {
		if strings.EqualFold(cond.Reason, reason) {
			reasonMatches = true
			break
		}
	}

	if !reasonMatches {
		return false, ""
	}

	if isWaiting, _ := isWaitingCondition(cond); isWaiting {
		return false, ""
	}

	desc := fmt.Sprintf("%s: %s (%s)", cond.Type, cond.Status, cond.Reason)
	if cond.Message != "" {
		desc = fmt.Sprintf("%s - %s", desc, cond.Message)
	}
	return true, desc
}

// CheckConditionsForPermanentFailure inspects []interface{} conditions (from untyped JSON)
// and returns an error if any indicates a permanent failure.
func CheckConditionsForPermanentFailure(conditionsInterface []interface{}) error {
	if len(conditionsInterface) == 0 {
		return nil
	}

	conditionsJSON, err := json.Marshal(conditionsInterface)
	if err != nil {
		return nil
	}

	var conditions []ControlPlaneCondition
	if err := json.Unmarshal(conditionsJSON, &conditions); err != nil {
		return nil
	}

	return CheckTypedConditionsForPermanentFailure(conditions)
}

func CheckTypedConditionsForPermanentFailure(conditions []ControlPlaneCondition) error {
	var failures []string
	for _, cond := range conditions {
		if failed, desc := isPermanentFailure(cond); failed {
			failures = append(failures, desc)
		}
	}

	if len(failures) == 0 {
		return nil
	}

	return fmt.Errorf("permanent failure detected:\n  %s", strings.Join(failures, "\n  "))
}

func k8sToControlPlaneCondition(c K8sCondition) ControlPlaneCondition {
	return ControlPlaneCondition{
		Type:    c.Type,
		Status:  c.Status,
		Reason:  c.Reason,
		Message: c.Message,
	}
}

func k8sToControlPlaneConditions(conditions []K8sCondition) []ControlPlaneCondition {
	typed := make([]ControlPlaneCondition, len(conditions))
	for i, c := range conditions {
		typed[i] = k8sToControlPlaneCondition(c)
	}
	return typed
}

func CheckK8sConditionsForPermanentFailure(conditions []K8sCondition) error {
	return CheckTypedConditionsForPermanentFailure(k8sToControlPlaneConditions(conditions))
}

// FormatK8sConditions formats K8sCondition slices for display.
func FormatK8sConditions(conditions []K8sCondition) string {
	return formatConditionsList(k8sToControlPlaneConditions(conditions))
}

// FormatNonTrueK8sConditions formats only K8sConditions that are not "True".
// Returns empty string if all conditions are "True" or if there are no conditions.
func FormatNonTrueK8sConditions(conditions []K8sCondition) string {
	if len(conditions) == 0 {
		return ""
	}
	var nonTrue []ControlPlaneCondition
	for _, c := range conditions {
		if c.Status != "True" {
			nonTrue = append(nonTrue, k8sToControlPlaneCondition(c))
		}
	}
	if len(nonTrue) == 0 {
		return ""
	}
	return formatConditionsList(nonTrue)
}

// GetInfrastructureResourceStatusFromK8sConditions converts infrastructure data from ClusterMonitorData
// into InfrastructureResourceStatus. Uses GetInfrastructureResourceStatusFromParsed for resource parsing
// and converts K8sCondition directly to ControlPlaneCondition for conditions.
func GetInfrastructureResourceStatusFromK8sConditions(resourcesInterface []interface{}, conditions []K8sCondition) InfrastructureResourceStatus {
	result := GetInfrastructureResourceStatusFromParsed(resourcesInterface, nil)
	result.Conditions = append(result.Conditions, k8sToControlPlaneConditions(conditions)...)
	return result
}

// FormatControlPlaneConditions formats control plane conditions for display (works for ARO, ROSA, etc.).
// It parses the JSON output from kubectl and returns a formatted string showing
// the status of each condition with visual indicators.
// formatConditionsList formats a slice of ControlPlaneCondition structs for display.
func formatConditionsList(conditions []ControlPlaneCondition) string {
	if len(conditions) == 0 {
		return "  (no conditions available)"
	}

	var result strings.Builder
	for _, cond := range conditions {
		// Check if this is a waiting condition disguised as a failure
		isWaiting, waitingDesc := isWaitingCondition(cond)

		// Determine the icon based on status and waiting detection
		icon := "⏳" // pending/unknown
		switch cond.Status {
		case "True":
			icon = "✅"
		case "False":
			if isWaiting {
				icon = "⏳" // waiting state, not a failure
			} else {
				icon = "🔄" // in-progress/retry
			}
		}

		// Format the condition line
		fmt.Fprintf(&result, "  %s %s: %s", icon, cond.Type, cond.Status)

		// Add context based on whether it's a waiting condition or regular status
		if cond.Status != "True" {
			if isWaiting {
				// Show user-friendly waiting description instead of misleading "ReconciliationFailed"
				fmt.Fprintf(&result, " (%s)", waitingDesc)
			} else if cond.Reason != "" {
				// Show the original reason for non-waiting conditions
				fmt.Fprintf(&result, " (%s)", cond.Reason)
			}
		}

		result.WriteString("\n")
	}

	return result.String()
}

// FormatControlPlaneConditionsFromParsed formats already-parsed conditions from monitor script output.
// Takes []interface{} from JSON unmarshaling and converts to formatted condition display.
func FormatControlPlaneConditionsFromParsed(conditionsInterface []interface{}) string {
	if len(conditionsInterface) == 0 {
		return "  (no conditions available)"
	}

	conditionsJSON, err := json.Marshal(conditionsInterface)
	if err != nil {
		return fmt.Sprintf("  (failed to marshal conditions: %v)", err)
	}

	var conditions []ControlPlaneCondition
	if err := json.Unmarshal(conditionsJSON, &conditions); err != nil {
		return fmt.Sprintf("  (failed to parse conditions: %v)", err)
	}

	return formatConditionsList(conditions)
}

// FormatNonTrueConditionsFromParsed formats only conditions that are NOT "True" from monitor script output.
// This is useful for showing problematic conditions even when the overall status is ready.
// Returns empty string if all conditions are "True" or if there are no conditions.
func FormatNonTrueConditionsFromParsed(conditionsInterface []interface{}) string {
	if len(conditionsInterface) == 0 {
		return ""
	}

	conditionsJSON, err := json.Marshal(conditionsInterface)
	if err != nil {
		return ""
	}

	var conditions []ControlPlaneCondition
	if err := json.Unmarshal(conditionsJSON, &conditions); err != nil {
		return ""
	}

	// Filter to only non-true conditions
	var nonTrueConditions []ControlPlaneCondition
	for _, cond := range conditions {
		if cond.Status != "True" {
			nonTrueConditions = append(nonTrueConditions, cond)
		}
	}

	if len(nonTrueConditions) == 0 {
		return ""
	}

	return formatConditionsList(nonTrueConditions)
}

// FormatControlPlaneConditions formats control plane conditions for display (works for ARO, ROSA, etc.).
// Takes JSON string from kubectl output.
func FormatControlPlaneConditions(jsonData string) string {
	if strings.TrimSpace(jsonData) == "" {
		return "  (no conditions available)"
	}

	// Parse the JSON - it could be a full status object or just conditions array
	var conditions []ControlPlaneCondition

	// Try parsing as conditions array first
	if err := json.Unmarshal([]byte(jsonData), &conditions); err != nil {
		// Try parsing as status object with conditions field
		var status struct {
			Conditions []ControlPlaneCondition `json:"conditions"`
		}
		if err := json.Unmarshal([]byte(jsonData), &status); err != nil {
			return fmt.Sprintf("  (failed to parse conditions: %v)", err)
		}
		conditions = status.Conditions
	}

	return formatConditionsList(conditions)
}

// AROClusterResourceStatus represents a resource entry from AROCluster status.resources[]
type AROClusterResourceStatus struct {
	Ready    bool `json:"ready"`
	Resource struct {
		Group   string `json:"group"`
		Kind    string `json:"kind"`
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"resource"`
}

// AROClusterStatus represents the status section of the AROCluster resource
type AROClusterStatus struct {
	Conditions []ControlPlaneCondition    `json:"conditions"`
	Resources  []AROClusterResourceStatus `json:"resources"`
	Ready      bool                       `json:"ready"`
}

// ResourceKindSummary holds the ready/total count for a single resource kind.
type ResourceKindSummary struct {
	Kind  string
	Ready int
	Total int
}

// InfrastructureResourceStatus holds the parsed state of AROCluster infrastructure resources.
type InfrastructureResourceStatus struct {
	TotalResources int
	ReadyResources int
	KindSummaries  []ResourceKindSummary
	Conditions     []ControlPlaneCondition
	NotReady       []AROClusterResourceStatus
}

// GetInfrastructureResourceStatusFromParsed converts already-parsed infrastructure data from monitor script
// into InfrastructureResourceStatus. This avoids duplicate kubectl calls.
func GetInfrastructureResourceStatusFromParsed(resourcesInterface, conditionsInterface []interface{}) InfrastructureResourceStatus {
	var result InfrastructureResourceStatus

	// Convert resources
	if len(resourcesInterface) > 0 {
		resourcesJSON, err := json.Marshal(resourcesInterface)
		if err == nil {
			var resources []AROClusterResourceStatus
			if err := json.Unmarshal(resourcesJSON, &resources); err == nil {
				result.TotalResources = len(resources)

				// Count ready and collect not-ready resources
				for _, r := range resources {
					if r.Ready {
						result.ReadyResources++
					} else {
						result.NotReady = append(result.NotReady, r)
					}
				}

				// Group resources by kind, preserving insertion order
				var kindOrder []string
				kindMap := make(map[string]*ResourceKindSummary)
				for _, r := range resources {
					kind := r.Resource.Kind
					if _, exists := kindMap[kind]; !exists {
						kindOrder = append(kindOrder, kind)
						kindMap[kind] = &ResourceKindSummary{Kind: kind}
					}
					kindMap[kind].Total++
					if r.Ready {
						kindMap[kind].Ready++
					}
				}

				for _, kind := range kindOrder {
					result.KindSummaries = append(result.KindSummaries, *kindMap[kind])
				}
			}
		}
	}

	// Convert conditions
	if len(conditionsInterface) > 0 {
		conditionsJSON, err := json.Marshal(conditionsInterface)
		if err == nil {
			var conditions []ControlPlaneCondition
			if err := json.Unmarshal(conditionsJSON, &conditions); err == nil {
				result.Conditions = conditions
			}
		}
	}

	return result
}

// GetInfrastructureResourceStatus fetches and parses AROCluster.status.resources[] and status.conditions.
// Returns an InfrastructureResourceStatus with per-kind breakdown and not-ready resource list.
// DEPRECATED: Prefer using GetInfrastructureResourceStatusFromParsed with monitor script data.
func GetInfrastructureResourceStatus(t *testing.T, kubeContext, namespace, clusterName string) InfrastructureResourceStatus {
	t.Helper()

	var result InfrastructureResourceStatus

	output, err := RunCommandQuiet(t, "kubectl", "--context", kubeContext, "-n", namespace,
		"get", "arocluster", clusterName, "-o", "jsonpath={.status}")
	if err != nil || strings.TrimSpace(output) == "" {
		return result
	}

	var status AROClusterStatus
	if err := json.Unmarshal([]byte(output), &status); err != nil {
		return result
	}

	result.TotalResources = len(status.Resources)
	result.Conditions = status.Conditions

	// Count ready and collect not-ready resources
	for _, r := range status.Resources {
		if r.Ready {
			result.ReadyResources++
		} else {
			result.NotReady = append(result.NotReady, r)
		}
	}

	// Group resources by kind, preserving insertion order
	var kindOrder []string
	kindMap := make(map[string]*ResourceKindSummary)
	for _, r := range status.Resources {
		kind := r.Resource.Kind
		if _, exists := kindMap[kind]; !exists {
			kindOrder = append(kindOrder, kind)
			kindMap[kind] = &ResourceKindSummary{Kind: kind}
		}
		kindMap[kind].Total++
		if r.Ready {
			kindMap[kind].Ready++
		}
	}

	for _, kind := range kindOrder {
		result.KindSummaries = append(result.KindSummaries, *kindMap[kind])
	}

	return result
}

// FormatInfrastructureProgress formats the infrastructure resource status as a box-style progress report.
func FormatInfrastructureProgress(status InfrastructureResourceStatus) string {
	var sb strings.Builder

	// Calculate label width dynamically from actual data
	labelWidth := len("Total") // minimum
	for _, ks := range status.KindSummaries {
		if len(ks.Kind) > labelWidth {
			labelWidth = len(ks.Kind)
		}
	}
	for _, cond := range status.Conditions {
		if len(cond.Type) > labelWidth {
			labelWidth = len(cond.Type)
		}
	}
	labelWidth += 2 // ensure at least 2 spaces between label and value

	const valueWidth = 36
	// emojiWidth accounts for the 2 visual columns an emoji occupies in the terminal.
	// Go's fmt.Sprintf counts an emoji as 1 rune, so we manually pad to avoid drift.
	const emojiWidth = 2
	// Inner width: " " + emoji(2) + " " + label + value + " "
	innerWidth := 1 + emojiWidth + 1 + labelWidth + valueWidth + 1

	border := strings.Repeat("─", innerWidth)

	// Center the title within the box
	title := "INFRASTRUCTURE RECONCILIATION"
	titlePad := innerWidth - len(title)
	titleLeft := titlePad / 2
	titleRight := titlePad - titleLeft

	// formatRow builds a row with emoji, label, and value.
	// Pads manually instead of using fmt %-*s to correctly handle emoji visual width.
	formatRow := func(emoji, label, value string) string {
		if len(value) > valueWidth {
			value = value[:valueWidth-3] + "..."
		}
		return "│ " + emoji + " " +
			label + strings.Repeat(" ", labelWidth-len(label)) +
			value + strings.Repeat(" ", valueWidth-len(value)) +
			" │\n"
	}

	sb.WriteString("┌" + border + "┐\n")
	sb.WriteString("│" + strings.Repeat(" ", titleLeft) + title + strings.Repeat(" ", titleRight) + "│\n")
	sb.WriteString("├" + border + "┤\n")

	// Per-kind breakdown
	for _, ks := range status.KindSummaries {
		icon := "⏳"
		if ks.Ready == ks.Total {
			icon = "✅"
		}
		sb.WriteString(formatRow(icon, ks.Kind, fmt.Sprintf("%d/%d", ks.Ready, ks.Total)))
	}

	// Summary separator and totals
	sb.WriteString("├" + border + "┤\n")

	if status.ReadyResources == status.TotalResources {
		sb.WriteString(formatRow("✅", "Total", fmt.Sprintf("%d/%d resources reconciled", status.ReadyResources, status.TotalResources)))
	} else {
		sb.WriteString(formatRow("📦", "Total", fmt.Sprintf("%d/%d resources reconciled", status.ReadyResources, status.TotalResources)))
	}

	// AROCluster conditions
	for _, cond := range status.Conditions {
		icon := "⏳"
		if cond.Status == "True" {
			icon = "✅"
		}
		detail := cond.Status
		if cond.Status != "True" && cond.Reason != "" {
			detail = fmt.Sprintf("%s (%s)", cond.Status, cond.Reason)
		}
		sb.WriteString(formatRow(icon, cond.Type, detail))
	}

	sb.WriteString("└" + border + "┘\n")

	// List not-ready resources by name for diagnostics
	if len(status.NotReady) > 0 {
		sb.WriteString(fmt.Sprintf("  ⏳ Not ready (%d):", len(status.NotReady)))
		for _, r := range status.NotReady {
			sb.WriteString(fmt.Sprintf(" %s/%s", r.Resource.Kind, r.Resource.Name))
		}
		sb.WriteString("\n")
	}

	return sb.String()
}

// ReportInfrastructureProgress prints infrastructure reconciliation status to TTY and test log.
func ReportInfrastructureProgress(t *testing.T, iteration int, elapsed, remaining time.Duration, status InfrastructureResourceStatus) {
	t.Helper()

	PrintToTTY("[%d] 📋 AROCluster infrastructure:\n", iteration)
	PrintToTTY("%s", FormatInfrastructureProgress(status))

	// Log summary for test output
	t.Logf("Infrastructure progress: %d/%d resources reconciled", status.ReadyResources, status.TotalResources)
}

// DumpNotReadyResourceDiagnostics fetches conditions and events for not-ready ASO resources
// and recent namespace events. Call this on timeout to understand why resources are stuck.
// Diagnostic output is printed to TTY/test log and saved to the results directory as an artifact.
//
// Always dumps namespace events even when notReady is empty, because conditions like
// NetworkInfrastructureReady can stay False even when all individual resources report ready=true.
func DumpNotReadyResourceDiagnostics(t *testing.T, context, namespace string, notReady []AROClusterResourceStatus) {
	t.Helper()

	var diagLog strings.Builder

	header := fmt.Sprintf("=== DIAGNOSTICS: Infrastructure timeout diagnostics (%s) ===", time.Now().Format("2006-01-02 15:04:05"))
	PrintToTTY("\n%s\n", header)
	diagLog.WriteString(header + "\n")
	t.Logf("Dumping diagnostics for %d not-ready resources", len(notReady))
	diagLog.WriteString(fmt.Sprintf("Namespace: %s\nNot-ready resources: %d\n", namespace, len(notReady)))

	for _, r := range notReady {
		// Use singular kind name (lowercase) with API group qualifier.
		// kubectl resolves this to the correct plural form via API discovery,
		// avoiding naive pluralization bugs (e.g., ManagedIdentity -> managedidentitys).
		resourceType := strings.ToLower(r.Resource.Kind)
		if r.Resource.Group != "" {
			resourceType = resourceType + "." + r.Resource.Group
		}

		sectionHeader := fmt.Sprintf("\n--- %s/%s ---", r.Resource.Kind, r.Resource.Name)
		PrintToTTY("%s\n", sectionHeader)
		diagLog.WriteString(sectionHeader + "\n")

		// Fetch resource conditions
		condOutput, err := RunCommandQuiet(t, "kubectl", "--context", context, "-n", namespace,
			"get", resourceType, r.Resource.Name,
			"-o", "jsonpath={range .status.conditions[*]}{.type}: {.status} ({.reason}) {.message}{\"\\n\"}{end}",
			"--request-timeout=10s")
		if err == nil && strings.TrimSpace(condOutput) != "" {
			PrintToTTY("Conditions:\n%s\n", condOutput)
			t.Logf("%s/%s conditions:\n%s", r.Resource.Kind, r.Resource.Name, condOutput)
			diagLog.WriteString("Conditions:\n" + condOutput + "\n")
		} else if err != nil {
			msg := fmt.Sprintf("Could not fetch conditions: %v", err)
			PrintToTTY("%s\n", msg)
			diagLog.WriteString(msg + "\n")
		}

		// Fetch events related to this resource
		evtOutput, err := RunCommandQuiet(t, "kubectl", "--context", context, "-n", namespace,
			"get", "events",
			"--field-selector", fmt.Sprintf("involvedObject.name=%s", r.Resource.Name),
			"--sort-by=.lastTimestamp",
			"--request-timeout=10s")
		if err == nil && strings.TrimSpace(evtOutput) != "" {
			PrintToTTY("Events:\n%s\n", evtOutput)
			t.Logf("%s/%s events:\n%s", r.Resource.Kind, r.Resource.Name, evtOutput)
			diagLog.WriteString("Events:\n" + evtOutput + "\n")
		} else if err != nil {
			msg := fmt.Sprintf("Could not fetch events: %v", err)
			PrintToTTY("%s\n", msg)
			diagLog.WriteString(msg + "\n")
		}
	}

	// Also dump recent namespace events for broader context
	nsHeader := fmt.Sprintf("\n--- Recent events in namespace %s ---", namespace)
	PrintToTTY("%s\n", nsHeader)
	diagLog.WriteString(nsHeader + "\n")
	evtOutput, err := RunCommandQuiet(t, "kubectl", "--context", context, "-n", namespace,
		"get", "events", "--sort-by=.lastTimestamp", "--request-timeout=10s")
	if err == nil && strings.TrimSpace(evtOutput) != "" {
		// Show last 30 lines to avoid flooding
		lines := strings.Split(evtOutput, "\n")
		if len(lines) > 31 {
			PrintToTTY("(showing last 30 of %d events)\n", len(lines)-1)
			lines = append(lines[:1], lines[len(lines)-30:]...) // header + last 30
		}
		trimmed := strings.Join(lines, "\n")
		PrintToTTY("%s\n", trimmed)
		diagLog.WriteString(trimmed + "\n")
	} else if err != nil {
		msg := fmt.Sprintf("Could not fetch namespace events: %v", err)
		PrintToTTY("%s\n", msg)
		diagLog.WriteString(msg + "\n")
	}
	PrintToTTY("=== END DIAGNOSTICS ===\n\n")
	diagLog.WriteString("\n=== END DIAGNOSTICS ===\n")

	// Save diagnostics to results directory as artifact
	saveDiagnosticsToFile(t, diagLog.String())
}

// DumpControlPlaneDiagnostics captures the CAPI control-plane and ASO HCP resource
// objects, their events, and the ARM HCP resource state. This is called on deployment
// failure because the ARM resource can contain status fields that are not represented
// in the ASO Kubernetes status schema (for example, properties.status.activeVersions).
func DumpControlPlaneDiagnostics(t *testing.T, context, namespace, controlPlaneName, hcpResourceName, hcpResourceID string) {
	t.Helper()

	var diagLog strings.Builder
	header := fmt.Sprintf("=== DIAGNOSTICS: Control-plane failure snapshot (%s) ===", time.Now().Format("2006-01-02 15:04:05"))
	PrintToTTY("\n%s\n", header)
	diagLog.WriteString(header + "\n")
	diagLog.WriteString(fmt.Sprintf("Namespace: %s\n", namespace))

	resources := []struct {
		kind         string
		resourceType string
		name         string
	}{
		{
			kind:         "AROControlPlane",
			resourceType: "arocontrolplane.controlplane.cluster.x-k8s.io",
			name:         controlPlaneName,
		},
		{
			kind:         "HcpOpenShiftCluster",
			resourceType: "hcpopenshiftcluster.redhatopenshift.azure.com",
			name:         hcpResourceName,
		},
	}

	for _, resource := range resources {
		sectionHeader := fmt.Sprintf("\n--- %s/%s ---", resource.kind, resource.name)
		PrintToTTY("%s\n", sectionHeader)
		diagLog.WriteString(sectionHeader + "\n")
		if resource.name == "" {
			msg := fmt.Sprintf("Could not fetch %s: resource name is empty", resource.kind)
			PrintToTTY("%s\n", msg)
			diagLog.WriteString(msg + "\n")
			continue
		}

		objectOutput, err := RunCommandQuiet(t, "kubectl", "--context", context, "-n", namespace,
			"get", resource.resourceType, resource.name, "-o", "json", "--request-timeout=10s")
		objectOutput = formatDiagnosticResourceOutput(objectOutput)
		if err != nil {
			msg := fmt.Sprintf("Could not fetch object: %v", err)
			PrintToTTY("%s\n", msg)
			diagLog.WriteString(msg + "\n")
		}
		if strings.TrimSpace(objectOutput) == "" {
			if err == nil {
				msg := "Object query returned no output"
				PrintToTTY("%s\n", msg)
				diagLog.WriteString(msg + "\n")
			}
		} else {
			PrintToTTY("%s\n", objectOutput)
			t.Logf("%s/%s snapshot:\n%s", resource.kind, resource.name, objectOutput)
			diagLog.WriteString(objectOutput + "\n")
		}

		eventOutput, eventErr := RunCommandQuiet(t, "kubectl", "--context", context, "-n", namespace,
			"get", "events",
			"--field-selector", fmt.Sprintf("involvedObject.kind=%s,involvedObject.name=%s", resource.kind, resource.name),
			"--sort-by=.lastTimestamp", "-o", "json", "--request-timeout=10s")
		eventOutput = redactDiagnosticOutput(eventOutput)
		if eventErr != nil {
			msg := fmt.Sprintf("Could not fetch object events: %v", eventErr)
			PrintToTTY("%s\n", msg)
			diagLog.WriteString(msg + "\n")
		} else if strings.TrimSpace(eventOutput) == "" {
			msg := "No events returned for this object"
			PrintToTTY("%s\n", msg)
			diagLog.WriteString(msg + "\n")
		} else {
			PrintToTTY("Events:\n%s\n", eventOutput)
			t.Logf("%s/%s events:\n%s", resource.kind, resource.name, eventOutput)
			diagLog.WriteString("Events:\n" + eventOutput + "\n")
		}
	}

	if hcpResourceID == "" {
		msg := "Could not query ARM HCP resource: resource ID is empty"
		PrintToTTY("%s\n", msg)
		diagLog.WriteString("\n--- ARM HcpOpenShiftCluster ---\n" + msg + "\n")
	} else {
		sectionHeader := "\n--- ARM HcpOpenShiftCluster state ---"
		PrintToTTY("%s\n", sectionHeader)
		diagLog.WriteString(sectionHeader + "\n")
		armOutput, err := RunCommandQuietWithTimeout(t, 30*time.Second, "az", "resource", "show",
			"--ids", hcpResourceID, "--query", "properties.{provisioningState:provisioningState,status:status}",
			"--output", "json", "--only-show-errors")
		armOutput = redactDiagnosticOutput(armOutput)
		if err != nil {
			msg := fmt.Sprintf("Could not fetch ARM HCP resource: %v", err)
			PrintToTTY("%s\n", msg)
			diagLog.WriteString(msg + "\n")
		}
		if strings.TrimSpace(armOutput) != "" {
			PrintToTTY("%s\n", armOutput)
			t.Logf("ARM HcpOpenShiftCluster snapshot:\n%s", armOutput)
			diagLog.WriteString(armOutput + "\n")
		}
	}

	PrintToTTY("=== END CONTROL-PLANE DIAGNOSTICS ===\n\n")
	diagLog.WriteString("\n=== END CONTROL-PLANE DIAGNOSTICS ===\n")
	saveDiagnosticsToFileWithPrefix(t, "control-plane-diagnostics", diagLog.String())
}

// redactDiagnosticOutput masks sensitive fields in structured diagnostics and known
// credential values from the process environment before output is printed or saved.
func redactDiagnosticOutput(output string) string {
	for key := range sensitiveEnvKeys {
		if secret := os.Getenv(key); secret != "" {
			output = strings.ReplaceAll(output, secret, "***REDACTED***")
		}
	}

	var value any
	if err := json.Unmarshal([]byte(output), &value); err != nil {
		return redactCommand(output)
	}
	redactDiagnosticValue(value)

	redacted, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return redactCommand(output)
	}
	return redactCommand(string(redacted))
}

func formatDiagnosticResourceOutput(output string) string {
	var resource map[string]any
	if err := json.Unmarshal([]byte(output), &resource); err != nil {
		return redactDiagnosticOutput(output)
	}
	if kind, _ := resource["kind"].(string); kind == "Status" {
		return redactDiagnosticOutput(output)
	}

	snapshot := make(map[string]any, 4)
	for _, key := range []string{"apiVersion", "kind", "spec", "status"} {
		if value, ok := resource[key]; ok {
			snapshot[key] = value
		}
	}
	if metadata, ok := resource["metadata"].(map[string]any); ok {
		metadataSnapshot := make(map[string]any, 5)
		for _, key := range []string{"name", "namespace", "uid", "generation", "creationTimestamp"} {
			if value, ok := metadata[key]; ok {
				metadataSnapshot[key] = value
			}
		}
		snapshot["metadata"] = metadataSnapshot
	}
	formatted, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return redactDiagnosticOutput(output)
	}
	return redactDiagnosticOutput(string(formatted))
}

func redactDiagnosticValue(value any) {
	switch typedValue := value.(type) {
	case map[string]any:
		for key, nestedValue := range typedValue {
			if isSensitiveDiagnosticField(key) {
				typedValue[key] = "***REDACTED***"
				continue
			}
			redactDiagnosticValue(nestedValue)
		}
	case []any:
		for _, nestedValue := range typedValue {
			redactDiagnosticValue(nestedValue)
		}
	}
}

func isSensitiveDiagnosticField(key string) bool {
	normalized := strings.ToLower(strings.NewReplacer("-", "", "_", "", ".", "", " ", "").Replace(key))
	for _, marker := range []string{"secret", "password", "passwd", "token", "credential", "privatekey", "connectionstring", "authorization", "sharedaccesssignature", "sas"} {
		if strings.Contains(normalized, marker) {
			return true
		}
	}
	return strings.Contains(normalized, "accesskey") && !strings.Contains(normalized, "id")
}

// saveDiagnosticsToFile writes diagnostic output to a timestamped file in the results directory.
func saveDiagnosticsToFile(t *testing.T, content string) {
	saveDiagnosticsToFileWithPrefix(t, "infra-diagnostics", content)
}

func saveDiagnosticsToFileWithPrefix(t *testing.T, prefix, content string) {
	t.Helper()

	resultsDir := GetResultsDir()
	if err := os.MkdirAll(resultsDir, 0750); err != nil {
		t.Logf("Warning: could not create results directory for diagnostics: %v", err)
		return
	}

	filename := fmt.Sprintf("%s-%s.log", prefix, time.Now().Format("20060102_150405"))
	filePath := filepath.Join(resultsDir, filename)

	if err := os.WriteFile(filePath, []byte(content), 0600); err != nil {
		t.Logf("Warning: could not save diagnostics to %s: %v", filePath, err)
		return
	}

	PrintToTTY("📄 Diagnostics saved to: %s\n", filePath)
	t.Logf("Diagnostics saved to: %s", filePath)
}

// RunCommandQuietWithTimeout executes a command without printing it to TTY and stops
// it if it exceeds timeout. The command is logged; the caller handles command output.
func RunCommandQuietWithTimeout(t *testing.T, timeout time.Duration, name string, args ...string) (string, error) {
	t.Helper()

	cmdStr := name
	if len(args) > 0 {
		cmdStr = fmt.Sprintf("%s %s", name, strings.Join(args, " "))
	}
	safeCmdStr := redactCommand(cmdStr)
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--ids" {
			safeCmdStr = strings.Replace(safeCmdStr, args[i+1], "***RESOURCE-ID-REDACTED***", 1)
		}
	}
	t.Logf("Executing command (quiet, timeout %s): %s", timeout, safeCmdStr)
	logCommandToFile(t.Name(), safeCmdStr)

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, name, args...) // #nosec G204 G702 -- test helper designed to execute arbitrary commands for test orchestration
	output, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return strings.TrimSpace(string(output)), fmt.Errorf("command timed out after %s: %w", timeout, ctx.Err())
	}
	return strings.TrimSpace(string(output)), err
}

// diagnosticsDeadline is the maximum time allowed for the entire diagnostics sweep.
// This bounds the total time spent collecting diagnostics on timeout, preventing hangs
// when the API server is degraded (MonitorCluster has no built-in timeout).
const diagnosticsDeadline = 2 * time.Minute

// CollectAndDumpInfraDiagnostics collects controller logs and infrastructure status via
// the monitor script, then dumps diagnostics for any not-ready resources. Call this on
// timeout in deployment wait loops to capture why resources are stuck.
//
// The entire sweep runs under a hard deadline to prevent hanging when the API server
// is unresponsive — MonitorCluster blocks on CombinedOutput() without a timeout,
// and per-resource kubectl calls add 10s each.
func CollectAndDumpInfraDiagnostics(t *testing.T, context, namespace, clusterName string) {
	t.Helper()

	// Deployment failures happen before TestVerification_ControllerLogSummary runs.
	// Capture controller logs here so failed runs retain the management-cluster logs
	// needed to diagnose CAPI, provider, and ASO reconciliation failures.
	PrintToTTY("--- Controller logs (failure snapshot) ---\n")
	summaries := GetAllControllerLogSummaries(t, context)
	resultsDir := GetResultsDir()
	summaries = SaveAllControllerLogs(t, context, resultsDir, summaries)
	PrintToTTY("%s", FormatControllerLogSummaries(summaries))
	t.Logf("Controller logs saved to %s", resultsDir)

	done := make(chan struct{})
	go func() {
		defer close(done)
		collectInfraDiagnostics(t, context, namespace, clusterName)
	}()

	select {
	case <-done:
		return
	case <-time.After(diagnosticsDeadline):
		PrintToTTY("⚠️  Diagnostics collection timed out after %v\n", diagnosticsDeadline)
		t.Logf("Warning: diagnostics collection timed out after %v", diagnosticsDeadline)
	}
}

// collectInfraDiagnostics is the inner implementation of CollectAndDumpInfraDiagnostics.
func collectInfraDiagnostics(t *testing.T, context, namespace, clusterName string) {
	t.Helper()
	config := NewTestConfig()
	controlPlaneName := config.GetProvisionedControlPlaneName()
	hcpResourceName := config.HCPResourceName
	if hcpResourceName == "" {
		hcpResourceName = controlPlaneName
	}
	hcpResourceID := config.BuildHCPResourceID()
	if hcpResourceID == "" && hcpResourceName != "" {
		if resourceID, err := RunCommandQuiet(t, "kubectl", "--context", context, "-n", namespace,
			"get", "hcpopenshiftcluster.redhatopenshift.azure.com", hcpResourceName,
			"-o", "jsonpath={.status.id}", "--request-timeout=10s"); err == nil {
			hcpResourceID = strings.TrimSpace(resourceID)
		}
	}
	DumpControlPlaneDiagnostics(t, context, namespace, controlPlaneName, hcpResourceName, hcpResourceID)

	data, err := MonitorCluster(t, context, namespace, clusterName)
	if err != nil {
		PrintToTTY("⚠️  Could not collect infrastructure diagnostics: %v\n", err)
		t.Logf("Warning: could not collect infrastructure diagnostics: %v", err)
		return
	}

	// Convert conditions to []interface{} for GetInfrastructureResourceStatusFromParsed
	var conditionsInterface []interface{}
	condJSON, err := json.Marshal(data.Infrastructure.Conditions)
	if err != nil {
		t.Logf("Warning: could not marshal infrastructure conditions: %v", err)
	} else if err := json.Unmarshal(condJSON, &conditionsInterface); err != nil {
		t.Logf("Warning: could not convert infrastructure conditions: %v", err)
	}

	infraStatus := GetInfrastructureResourceStatusFromParsed(data.Infrastructure.Resources, conditionsInterface)
	DumpNotReadyResourceDiagnostics(t, context, namespace, infraStatus.NotReady)
}

// EnsureAzureCredentialsSet ensures Azure credentials are available as environment variables.
// If AZURE_TENANT_ID or AZURE_SUBSCRIPTION_ID are not set, it auto-extracts them from
// the Azure CLI. This is critical for the deployment script which needs these env vars
// to configure the ASO controller credentials in the Kind cluster.
//
// Returns an error if credentials cannot be obtained (Azure CLI not logged in or failed).
func EnsureAzureCredentialsSet(t *testing.T) error {
	t.Helper()

	// Check and set AZURE_TENANT_ID
	if os.Getenv("AZURE_TENANT_ID") == "" {
		output, err := RunCommandQuiet(t, "az", "account", "show", "--query", "tenantId", "-o", "tsv")
		if err != nil {
			return fmt.Errorf("AZURE_TENANT_ID not set and could not extract from Azure CLI: %w", err)
		}
		tenantID := strings.TrimSpace(output)
		if tenantID == "" {
			return fmt.Errorf("AZURE_TENANT_ID not set and Azure CLI returned empty tenant ID")
		}
		if err := os.Setenv("AZURE_TENANT_ID", tenantID); err != nil {
			return fmt.Errorf("failed to set AZURE_TENANT_ID: %w", err)
		}
		t.Logf("AZURE_TENANT_ID auto-extracted from Azure CLI")
	}

	// Check and set AZURE_SUBSCRIPTION_ID (if neither ID nor NAME is set)
	if os.Getenv("AZURE_SUBSCRIPTION_ID") == "" && os.Getenv("AZURE_SUBSCRIPTION_NAME") == "" {
		output, err := RunCommandQuiet(t, "az", "account", "show", "--query", "id", "-o", "tsv")
		if err != nil {
			return fmt.Errorf("AZURE_SUBSCRIPTION_ID not set and could not extract from Azure CLI: %w", err)
		}
		subID := strings.TrimSpace(output)
		if subID == "" {
			return fmt.Errorf("AZURE_SUBSCRIPTION_ID not set and Azure CLI returned empty subscription ID")
		}
		if err := os.Setenv("AZURE_SUBSCRIPTION_ID", subID); err != nil {
			return fmt.Errorf("failed to set AZURE_SUBSCRIPTION_ID: %w", err)
		}
		t.Logf("AZURE_SUBSCRIPTION_ID auto-extracted from Azure CLI")
	}

	return nil
}

// EnsureAWSCredentialsSet checks that required AWS credential environment variables are set.
// Unlike Azure, AWS CLI does not support auto-extraction of credentials from the CLI session,
// so this function only validates that the required env vars are present.
func EnsureAWSCredentialsSet(t *testing.T) error {
	t.Helper()

	var missing []string
	for _, envVar := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_REGION"} {
		if os.Getenv(envVar) == "" {
			missing = append(missing, envVar)
		}
	}

	if len(missing) > 0 {
		return fmt.Errorf("required AWS credential environment variables not set: %v\n\n"+
			"Please set the following before running tests:\n"+
			"  export AWS_ACCESS_KEY_ID=<your-access-key-id>\n"+
			"  export AWS_SECRET_ACCESS_KEY=<your-secret-access-key>\n"+
			"  export AWS_REGION=<your-aws-region>",
			missing)
	}

	t.Log("AWS credentials are set")
	return nil
}

// ResolveDockerConfigPath returns the path to the Docker config file following Docker's
// standard convention:
//  1. $DOCKER_SECRETS/config.json (if DOCKER_SECRETS is set)
//  2. $HOME/.docker/config.json (default)
//
// Returns the path and true if the file exists, or empty string and false otherwise.
func ResolveDockerConfigPath() (string, bool) {
	if dockerConfig := os.Getenv("DOCKER_SECRETS"); dockerConfig != "" {
		path := filepath.Join(dockerConfig, "config.json")
		if FileExists(path) {
			return path, true
		}
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", false
	}

	path := filepath.Join(homeDir, ".docker", "config.json")
	if FileExists(path) {
		return path, true
	}

	return "", false
}

// GenerateKindConfig creates a Kind cluster configuration file at the expected path
// for setup-kind-cluster.sh. The config mounts the Docker config into the Kind node
// to enable pulling from private registries (e.g., quay.io/acm-d/).
//
// If no Docker config file is found, skips generation and logs a warning.
// Returns the path to the generated file (empty if skipped) and any error.
func GenerateKindConfig(t *testing.T, repoDir, clusterName string) (string, error) {
	t.Helper()

	dockerConfigPath, found := ResolveDockerConfigPath()
	if !found {
		t.Log("Warning: no Docker config found ($DOCKER_SECRETS/config.json or ~/.docker/config.json)")
		t.Log("Kind nodes will not have registry credentials - private image pulls may fail")
		return "", nil
	}

	kindConfigPath := filepath.Join(repoDir, "scripts", fmt.Sprintf("kind-config-%s.yaml", clusterName))

	content := fmt.Sprintf(`kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
containerdConfigPatches:
- |-
  [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc]
    [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc.options]
      SystemdCgroup = true
nodes:
- role: control-plane
  extraMounts:
  - hostPath: "%s"
    containerPath: /var/lib/kubelet/config.json
`, dockerConfigPath)

	// #nosec G306 - kind config is non-sensitive (contains path reference, not credentials)
	if err := os.WriteFile(kindConfigPath, []byte(content), 0644); err != nil {
		return "", fmt.Errorf("failed to write kind config %s: %w", kindConfigPath, err)
	}

	t.Logf("Generated kind config: %s (using Docker config: %s)", kindConfigPath, dockerConfigPath)
	return kindConfigPath, nil
}

// PatchASOCredentialsSecret patches the aso-controller-settings secret with Azure credentials.
// The cluster-api-installer helm chart creates this secret with empty values, so we need to
// patch it with actual credentials after deployment.
//
// This function:
// 1. Gets AZURE_TENANT_ID and AZURE_SUBSCRIPTION_ID from environment (or extracts from Azure CLI)
// 2. Optionally includes AZURE_CLIENT_ID and AZURE_CLIENT_SECRET if both are set
// 3. Patches the secret in the controller namespace (capz-system or multicluster-engine)
//
// Service principal credentials (AZURE_CLIENT_ID/AZURE_CLIENT_SECRET) are optional for local
// development but required for ASO to work in Kind clusters since Kind cannot use managed
// identity or workload identity.
//
// Returns an error if credentials cannot be obtained or patching fails.
func PatchASOCredentialsSecret(t *testing.T, kubeContext string) error {
	t.Helper()

	// Ensure credentials are available
	if err := EnsureAzureCredentialsSet(t); err != nil {
		return fmt.Errorf("failed to ensure Azure credentials: %w", err)
	}

	tenantID := os.Getenv("AZURE_TENANT_ID")
	subscriptionID := os.Getenv("AZURE_SUBSCRIPTION_ID")

	if tenantID == "" || subscriptionID == "" {
		return fmt.Errorf("AZURE_TENANT_ID or AZURE_SUBSCRIPTION_ID is empty after extraction")
	}

	// Build the patch JSON with required credentials
	// Start with tenant ID and subscription ID (always required)
	patchData := map[string]string{
		"AZURE_TENANT_ID":       tenantID,
		"AZURE_SUBSCRIPTION_ID": subscriptionID,
	}

	// Add service principal credentials if available
	// These are optional for local development but required for ASO to work in Kind clusters
	clientID := os.Getenv("AZURE_CLIENT_ID")
	clientSecret := os.Getenv("AZURE_CLIENT_SECRET")
	if (clientID == "") != (clientSecret == "") {
		return fmt.Errorf("AZURE_CLIENT_ID and AZURE_CLIENT_SECRET must both be set or both be empty")
	}
	if clientID != "" && clientSecret != "" {
		patchData["AZURE_CLIENT_ID"] = clientID
		patchData["AZURE_CLIENT_SECRET"] = clientSecret
		t.Log("Including service principal credentials in ASO secret patch")
	}

	// Build the JSON patch
	patch := map[string]any{"stringData": patchData}
	patchJSON, err := json.Marshal(patch)
	if err != nil {
		return fmt.Errorf("failed to marshal ASO patch JSON: %w", err)
	}

	// Write patch to a temp file so credentials don't appear in command args or logs
	tmpFile, err := os.CreateTemp("", "aso-patch-*.json")
	if err != nil {
		return fmt.Errorf("failed to create temp file for ASO patch: %w", err)
	}
	t.Cleanup(func() { _ = os.Remove(tmpFile.Name()) })
	if _, err := tmpFile.Write(patchJSON); err != nil {
		if closeErr := tmpFile.Close(); closeErr != nil {
			return fmt.Errorf("failed to write ASO patch file: %w (also failed to close: %v)", err, closeErr)
		}
		return fmt.Errorf("failed to write ASO patch file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("failed to close ASO patch temp file: %w", err)
	}

	// Get controller namespace from config
	config := NewTestConfig()

	output, err := RunCommandQuiet(t, "kubectl", "--context", kubeContext,
		"-n", config.CAPZNamespace, "patch", "secret", "aso-controller-settings",
		"--type=merge", "--patch-file", tmpFile.Name())
	if err != nil {
		return fmt.Errorf("failed to patch aso-controller-settings secret: %w\nOutput: %s", err, output)
	}

	t.Log("Patched aso-controller-settings secret with Azure credentials")
	return nil
}

// MaxDomainPrefixLength is the maximum allowed length for ARO domain prefix.
// Azure/ARO enforces this limit on the AROControlPlane spec.domainPrefix field.
const MaxDomainPrefixLength = 15

// MaxExternalAuthIDLength is the maximum allowed length for ExternalAuth resource ID.
// Azure enforces this limit on the ExternalAuth resource name.
const MaxExternalAuthIDLength = 15

// ExternalAuthIDSuffix is the suffix appended to CS_CLUSTER_NAME to form the ExternalAuth ID.
// The ExternalAuth resource name is constructed as ${CS_CLUSTER_NAME}-ea.
const ExternalAuthIDSuffix = "-ea"

// MaxClusterNamePrefixLength is the maximum allowed length for CS_CLUSTER_NAME,
// calculated as MaxExternalAuthIDLength minus the length of ExternalAuthIDSuffix.
// This ensures the resulting ExternalAuth ID (${CS_CLUSTER_NAME}-ea) stays within limits.
const MaxClusterNamePrefixLength = MaxExternalAuthIDLength - len(ExternalAuthIDSuffix) // 12

// GetDomainPrefix returns the domain prefix that will be used for the ARO cluster.
// The domain prefix is derived from CAPI_USER and DEPLOYMENT_ENV environment variables
// in the format "${CAPI_USER}-${DEPLOYMENT_ENV}".
func GetDomainPrefix(user, environment string) string {
	return fmt.Sprintf("%s-%s", user, environment)
}

// ValidateDomainPrefix checks if the domain prefix length is within the allowed limit.
// Returns an error with a descriptive message if the prefix exceeds MaxDomainPrefixLength (15 chars).
// The domain prefix is derived from CAPI_USER and DEPLOYMENT_ENV in the format "${CAPI_USER}-${DEPLOYMENT_ENV}".
func ValidateDomainPrefix(user, environment string) error {
	prefix := GetDomainPrefix(user, environment)
	if len(prefix) > MaxDomainPrefixLength {
		return fmt.Errorf(
			"domain prefix '%s' (%d chars) exceeds maximum length of %d characters\n"+
				"  CAPI_USER='%s' (%d chars) + '-' + DEPLOYMENT_ENV='%s' (%d chars) = %d chars\n"+
				"  Suggestion: Use shorter values for CAPI_USER or DEPLOYMENT_ENV environment variables",
			prefix, len(prefix), MaxDomainPrefixLength,
			user, len(user), environment, len(environment), len(prefix))
	}
	return nil
}

// Azure enforces ARO HCP node pool names via ^[a-zA-Z][-a-zA-Z0-9]{1,13}[a-zA-Z0-9]$ (3-15 chars).
const MaxNodePoolNameLength = 15

// NodePoolSuffix is appended to NAME_PREFIX to form the node pool name (${NAME_PREFIX}-mp1).
const NodePoolSuffix = "-mp1"

// MaxNamePrefixLength ensures ${NAME_PREFIX}-mp1 stays within MaxNodePoolNameLength.
const MaxNamePrefixLength = MaxNodePoolNameLength - len(NodePoolSuffix) // 11

// aroHCPNodePoolNameRegex is the Azure-enforced pattern for ARO HCP node pool names.
var aroHCPNodePoolNameRegex = regexp.MustCompile(`^[a-zA-Z][-a-zA-Z0-9]{1,13}[a-zA-Z0-9]$`)

// ValidateNamePrefix checks if NAME_PREFIX produces a valid ARO HCP node pool name
// when combined with NodePoolSuffix. Returns nil if namePrefix is empty (optional).
func ValidateNamePrefix(namePrefix string) error {
	if namePrefix == "" {
		return nil
	}
	nodePoolName := namePrefix + NodePoolSuffix
	if len(namePrefix) > MaxNamePrefixLength {
		return fmt.Errorf(
			"NAME_PREFIX '%s' (%d chars) exceeds maximum length of %d characters\n"+
				"  Node pool name would be '%s' (%d chars), exceeding ARO HCP limit of %d chars\n"+
				"  ARO HCP node pool names must match: ^[a-zA-Z][-a-zA-Z0-9]{1,13}[a-zA-Z0-9]$\n"+
				"  Suggestion: Use a shorter NAME_PREFIX (max %d chars)",
			namePrefix, len(namePrefix), MaxNamePrefixLength,
			nodePoolName, len(nodePoolName), MaxNodePoolNameLength,
			MaxNamePrefixLength)
	}
	if !aroHCPNodePoolNameRegex.MatchString(nodePoolName) {
		return fmt.Errorf(
			"NAME_PREFIX '%s' creates invalid node pool name '%s'\n"+
				"  ARO HCP node pool names must match: ^[a-zA-Z][-a-zA-Z0-9]{1,13}[a-zA-Z0-9]$\n"+
				"  Suggestion: start with a letter and use only letters, numbers, and '-'",
			namePrefix, nodePoolName)
	}
	return nil
}

// RFC1123NameRegex is a regex for RFC 1123 subdomain name validation.
// Names must consist of lowercase alphanumeric characters or '-', and must start
// and end with an alphanumeric character.
var RFC1123NameRegex = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

const MaxRFC1123NameLength = 63
const MaxAzureResourceGroupNameLength = 90

// SanitizeToRFC1123 converts an arbitrary string into an RFC 1123 compliant name.
// Lowercases, replaces non-alphanumeric characters with hyphens, collapses
// consecutive hyphens, and trims leading/trailing hyphens.
// Returns empty string if the input sanitizes to nothing.
func SanitizeToRFC1123(name string) string {
	s := strings.ToLower(name)
	s = regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	return s
}

// ValidateRFC1123Name validates that a name complies with RFC 1123 subdomain naming.
// RFC 1123 subdomain names must:
// - Consist of lowercase alphanumeric characters or '-'
// - Start and end with an alphanumeric character
// - Not be empty
//
// This is used to validate environment variables like CAPI_USER, CS_CLUSTER_NAME,
// and DEPLOYMENT_ENV before deployment, preventing late failures in CR deployment.
//
// Parameters:
//   - name: the value to validate
//   - varName: the environment variable name (for error messages)
//
// Returns nil if valid, or an error with remediation suggestion if invalid.
func ValidateRFC1123Name(name, varName string) error {
	if name == "" {
		return fmt.Errorf("%s is empty: must be a non-empty RFC 1123 compliant name", varName)
	}
	if len(name) > MaxRFC1123NameLength {
		return fmt.Errorf("%s '%s' is %d characters long; RFC 1123 names must be at most %d characters", varName, name, len(name), MaxRFC1123NameLength)
	}

	if RFC1123NameRegex.MatchString(name) {
		return nil
	}

	// Build detailed error message with specific issues
	var issues []string

	// Check for uppercase letters
	if strings.ToLower(name) != name {
		issues = append(issues, "contains uppercase letters")
	}

	// Check for invalid characters (not alphanumeric or hyphen)
	invalidChars := regexp.MustCompile(`[^a-z0-9-]`)
	if invalidChars.MatchString(strings.ToLower(name)) {
		issues = append(issues, "contains invalid characters (only lowercase a-z, 0-9, and '-' are allowed)")
	}

	// Check if starts with non-alphanumeric
	if len(name) > 0 && !regexp.MustCompile(`^[a-z0-9]`).MatchString(strings.ToLower(name)) {
		issues = append(issues, "must start with a lowercase alphanumeric character")
	}

	// Check if ends with non-alphanumeric
	if len(name) > 0 && !regexp.MustCompile(`[a-z0-9]$`).MatchString(strings.ToLower(name)) {
		issues = append(issues, "must end with a lowercase alphanumeric character")
	}

	// Generate suggested fix (lowercase, replace invalid chars)
	suggested := strings.ToLower(name)
	suggested = regexp.MustCompile(`[^a-z0-9-]`).ReplaceAllString(suggested, "-")
	suggested = strings.Trim(suggested, "-")
	if suggested == "" {
		suggested = "valid-name"
	}

	return fmt.Errorf(
		"%s '%s' is not RFC 1123 compliant:\n"+
			"  Issues: %s\n"+
			"  RFC 1123 requires: lowercase alphanumeric characters or '-', must start and end with alphanumeric\n"+
			"  Suggested fix: export %s=%s",
		varName, name, strings.Join(issues, "; "), varName, suggested)
}

// ValidateAzureResourceGroupName validates an Azure resource group name.
func ValidateAzureResourceGroupName(name string) error {
	if name == "" {
		return fmt.Errorf("RESOURCEGROUPNAME is empty: an Azure resource group name is required")
	}
	runeCount := len([]rune(name))
	if runeCount > MaxAzureResourceGroupNameLength {
		return fmt.Errorf("RESOURCEGROUPNAME '%s' is %d characters long; Azure resource group names must be at most %d characters", name, runeCount, MaxAzureResourceGroupNameLength)
	}
	if strings.HasSuffix(name, ".") {
		return fmt.Errorf("RESOURCEGROUPNAME '%s' cannot end with a period", name)
	}
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("_().-", r) {
			continue
		}
		return fmt.Errorf("RESOURCEGROUPNAME '%s' contains invalid character %q; use letters, numbers, underscores, parentheses, hyphens, or periods", name, r)
	}
	return nil
}

// GetExternalAuthID returns the ExternalAuth resource ID that will be created for the ARO cluster.
// The ExternalAuth ID is derived from CS_CLUSTER_NAME (clusterNamePrefix) with the suffix "-ea".
func GetExternalAuthID(clusterNamePrefix string) string {
	return clusterNamePrefix + ExternalAuthIDSuffix
}

// ValidateExternalAuthID checks if the ExternalAuth ID length is within the allowed limit.
// Returns an error with a descriptive message if the ID exceeds MaxExternalAuthIDLength (15 chars).
// The ExternalAuth ID is constructed as ${CS_CLUSTER_NAME}-ea.
//
// This validation catches deployment failures early in prerequisites, rather than waiting
// for the CR reconciliation phase where the error "ExternalAuth id '...' is X characters long -
// its length exceeds the maximum length allowed of 15 characters" would occur.
func ValidateExternalAuthID(clusterNamePrefix string) error {
	externalAuthID := GetExternalAuthID(clusterNamePrefix)
	if len(externalAuthID) > MaxExternalAuthIDLength {
		// Calculate a suggested shorter name
		suggestedName := clusterNamePrefix
		if len(clusterNamePrefix) > MaxClusterNamePrefixLength {
			suggestedName = clusterNamePrefix[:MaxClusterNamePrefixLength]
		}

		return fmt.Errorf(
			"ExternalAuth ID '%s' (%d chars) exceeds maximum length of %d characters\n"+
				"  CS_CLUSTER_NAME='%s' (%d chars) + '-ea' (3 chars) = %d chars\n"+
				"  CS_CLUSTER_NAME must be ≤%d characters to allow for the '-ea' suffix\n"+
				"  Suggestion: export CS_CLUSTER_NAME=%s",
			externalAuthID, len(externalAuthID), MaxExternalAuthIDLength,
			clusterNamePrefix, len(clusterNamePrefix), len(externalAuthID),
			MaxClusterNamePrefixLength,
			suggestedName)
	}
	return nil
}

// DefaultHealthCheckTimeout is the default timeout for cluster health checks
const DefaultHealthCheckTimeout = 2 * time.Minute

// DefaultApplyMaxRetries is the default maximum number of retries for kubectl apply
const DefaultApplyMaxRetries = 5

// DefaultApplyRetryDelay is the initial delay between kubectl apply retries
const DefaultApplyRetryDelay = 10 * time.Second

// WaitForClusterHealthy checks if the Kind cluster API server is responsive.
// It performs a simple kubectl get nodes command to verify connectivity.
// This function retries with exponential backoff until the cluster responds or timeout is reached.
//
// Use this before applying CRs after a long controller startup period, as the API server
// may become temporarily unresponsive due to resource exhaustion or network issues.
func WaitForClusterHealthy(t *testing.T, kubeContext string, timeout time.Duration) error {
	t.Helper()

	if timeout == 0 {
		timeout = DefaultHealthCheckTimeout
	}

	startTime := time.Now()
	attempt := 0
	baseDelay := 5 * time.Second

	PrintToTTY("\n=== Checking cluster health ===\n")
	PrintToTTY("Context: %s | Timeout: %v\n", kubeContext, timeout)
	t.Logf("Checking cluster health (context: %s, timeout: %v)", kubeContext, timeout)

	for {
		attempt++
		elapsed := time.Since(startTime)

		if elapsed > timeout {
			PrintToTTY("❌ Cluster health check timed out after %v\n\n", elapsed.Round(time.Second))
			return fmt.Errorf("cluster health check timed out after %v", elapsed.Round(time.Second))
		}

		// Try a simple kubectl command to check API server responsiveness
		PrintToTTY("[%d] Checking API server responsiveness...\n", attempt)

		_, err := RunCommandQuiet(t, "kubectl", "--context", kubeContext, "get", "nodes", "--request-timeout=10s")
		if err == nil {
			PrintToTTY("✅ Cluster is healthy and responding\n\n")
			t.Log("Cluster is healthy and responding")
			return nil
		}

		// Calculate next delay with exponential backoff (capped at 30 seconds)
		delay := baseDelay * time.Duration(attempt)
		if delay > 30*time.Second {
			delay = 30 * time.Second
		}

		remaining := timeout - elapsed
		if delay > remaining {
			delay = remaining
		}

		PrintToTTY("[%d] ⚠️  API server not responding: %v\n", attempt, err)
		PrintToTTY("[%d] ⏳ Retrying in %v (elapsed: %v, remaining: %v)\n", attempt, delay.Round(time.Second), elapsed.Round(time.Second), remaining.Round(time.Second))
		t.Logf("Cluster health check failed (attempt %d): %v, retrying in %v", attempt, err, delay.Round(time.Second))

		time.Sleep(delay)
	}
}

// ApplyWithRetry applies a YAML file using kubectl with retry logic and exponential backoff.
// This is useful when the API server may be temporarily unresponsive after long controller
// startup periods.
//
// Parameters:
//   - t: testing context
//   - kubeContext: kubectl context to use
//   - yamlPath: path to the YAML file to apply
//   - maxRetries: maximum number of retry attempts (use 0 for default of 5)
//
// Returns nil on success, or an error if all retries are exhausted.
func ApplyWithRetry(t *testing.T, kubeContext, yamlPath string, maxRetries int) error {
	t.Helper()
	// Apply without forcing namespace - let resources use their own namespace from YAML
	return ApplyWithRetryInNamespace(t, kubeContext, "", yamlPath, maxRetries)
}

// ApplyWithRetryInNamespace applies a YAML file with retry logic to a specific namespace.
// Parameters:
//   - kubeContext: kubectl context to use
//   - namespace: Kubernetes namespace to apply resources to
//   - yamlPath: path to the YAML file to apply
//   - maxRetries: maximum number of retry attempts (use 0 for default of 5)
//
// Returns nil on success, or an error if all retries are exhausted.
func ApplyWithRetryInNamespace(t *testing.T, kubeContext, namespace, yamlPath string, maxRetries int) error {
	t.Helper()

	if maxRetries <= 0 {
		maxRetries = DefaultApplyMaxRetries
	}

	var output string
	var commandErr error
	attempt := 0

	policy := RetryPolicy{
		MaxAttempts:    maxRetries,
		InitialDelay:   DefaultApplyRetryDelay,
		MaxDelay:       60 * time.Second,
		JitterFraction: 0.1,
		Sleep: func(delay time.Duration) {
			PrintToTTY("[%d/%d] ⚠️  Retryable error: %v\n", attempt, maxRetries, commandErr)

			if netErr := DetectNetworkError(output + " " + commandErr.Error()); netErr != nil {
				PrintToTTY("[%d/%d] 🔍 %s: %s\n", attempt, maxRetries, netErr.ErrorType, netErr.Message)
				t.Logf("Network error detected (%s): %s", netErr.ErrorType, netErr.Message)
			}

			PrintToTTY("[%d/%d] ⏳ Waiting %v before retry...\n", attempt, maxRetries, delay.Round(time.Second))
			t.Logf("Apply failed (attempt %d/%d): %v, retrying in %v", attempt, maxRetries, commandErr, delay.Round(time.Second))
			time.Sleep(delay)
		},
	}

	retryErr := policy.Execute(func() error {
		attempt++
		// Build kubectl command - skip namespace flag if namespace is empty.
		if namespace == "" {
			PrintToTTY("[%d/%d] Applying %s...\n", attempt, maxRetries, yamlPath)
			t.Logf("Applying %s (attempt %d/%d)", yamlPath, attempt, maxRetries)
			output, commandErr = RunCommandQuiet(t, "kubectl", "--context", kubeContext, "apply", "--validate=warn", "-f", yamlPath)
		} else {
			PrintToTTY("[%d/%d] Applying %s to namespace %s...\n", attempt, maxRetries, yamlPath, namespace)
			t.Logf("Applying %s to namespace %s (attempt %d/%d)", yamlPath, namespace, attempt, maxRetries)
			output, commandErr = RunCommandQuiet(t, "kubectl", "--context", kubeContext, "-n", namespace, "apply", "--validate=warn", "-f", yamlPath)
		}

		if commandErr == nil || IsKubectlApplySuccess(output) {
			return nil
		}
		return commandErr
	}, func(err error) bool {
		return isRetryableKubectlError(output, err)
	})

	if retryErr == nil {
		PrintToTTY("✅ Successfully applied %s\n", yamlPath)
		t.Logf("Successfully applied %s", yamlPath)
		return nil
	}

	if !isRetryableKubectlError(output, retryErr) {
		PrintToTTY("❌ Non-retryable error applying %s: %v\n", yamlPath, retryErr)
		t.Logf("Non-retryable error applying %s: %v\nOutput: %s", yamlPath, retryErr, output)
	} else {
		PrintToTTY("❌ Failed to apply %s after %d attempts: %v\n", yamlPath, maxRetries, retryErr)
		t.Logf("Failed to apply %s after %d attempts: %v\nOutput: %s", yamlPath, attempt, retryErr, output)
	}

	if netErr := DetectNetworkError(output + " " + retryErr.Error()); netErr != nil {
		PrintToTTY("%s", FormatNetworkError(netErr))
		t.Log(FormatNetworkError(netErr))
	}

	if attempt == 1 && !isRetryableKubectlError(output, retryErr) {
		return fmt.Errorf("failed to apply %s: %w\nOutput: %s", yamlPath, retryErr, output)
	}
	return fmt.Errorf("failed to apply %s after %d attempts: %w\nOutput: %s", yamlPath, attempt, retryErr, output)
}

// isRetryableKubectlError determines if a kubectl error is retryable.
// Returns true for transient errors like connection issues, timeouts, and server unavailability.
func isRetryableKubectlError(output string, err error) bool {
	if err == nil {
		return false
	}

	// Combine error message and output for checking
	combined := strings.ToLower(output + " " + err.Error())

	// Retryable error patterns (transient issues)
	retryablePatterns := []string{
		"connection refused",
		"was refused",
		"connection reset",
		"connection lost",
		"client connection lost",
		"tls handshake timeout",
		"i/o timeout",
		"net/http",
		"context deadline exceeded",
		"server unavailable",
		"service unavailable",
		"gateway timeout",
		"too many requests",
		"internal server error",
		"http2",
		"dial tcp",
		"no such host",
		"temporary failure",
		"connection timed out",
	}

	for _, pattern := range retryablePatterns {
		if strings.Contains(combined, pattern) {
			return true
		}
	}

	return false
}

// AzureErrorInfo contains information about a detected Azure error and remediation steps.
type AzureErrorInfo struct {
	ErrorType   string   // Short error type identifier (e.g., "insufficient_privileges")
	Message     string   // Human-readable error description
	Remediation []string // Steps to fix the error
}

// DetectAzureError analyzes command output for known Azure error patterns
// and returns detailed error information with remediation steps.
// Returns nil if no known Azure error pattern is detected.
//
// This function helps provide actionable guidance when Azure operations fail,
// particularly during service principal creation, RBAC operations, and resource provisioning.
func DetectAzureError(output string) *AzureErrorInfo {
	lowerOutput := strings.ToLower(output)

	// Insufficient privileges error (service principal creation, role assignments)
	if strings.Contains(lowerOutput, "insufficient privileges") {
		return &AzureErrorInfo{
			ErrorType: "insufficient_privileges",
			Message:   "Azure operation failed due to insufficient privileges",
			Remediation: []string{
				"Verify you have the required Azure AD role to create service principals:",
				"  - Application Administrator, or",
				"  - Cloud Application Administrator, or",
				"  - Global Administrator (not recommended for production)",
				"Run: az ad signed-in-user show --query displayName -o tsv",
				"Check your role assignments: az role assignment list --assignee $(az ad signed-in-user show --query id -o tsv) --all",
				"Contact your Azure AD administrator if you need elevated permissions",
			},
		}
	}

	// Authorization failed error
	if strings.Contains(lowerOutput, "authorizationfailed") ||
		strings.Contains(lowerOutput, "authorization failed") ||
		strings.Contains(lowerOutput, "does not have authorization") {
		return &AzureErrorInfo{
			ErrorType: "authorization_failed",
			Message:   "Azure authorization failed for the requested operation",
			Remediation: []string{
				"Verify you have the required RBAC role on the subscription/resource group:",
				"  - Contributor, or",
				"  - Owner (for role assignments)",
				"Check your subscription access: az account show",
				"List your role assignments: az role assignment list --assignee $(az ad signed-in-user show --query id -o tsv) --all",
				"Ensure you're using the correct subscription: az account set --subscription <subscription-id>",
			},
		}
	}

	// Subscription not found or access denied
	if strings.Contains(lowerOutput, "subscriptionnotfound") ||
		strings.Contains(lowerOutput, "subscription not found") ||
		strings.Contains(lowerOutput, "subscription was not found") {
		return &AzureErrorInfo{
			ErrorType: "subscription_not_found",
			Message:   "The specified Azure subscription was not found or you don't have access",
			Remediation: []string{
				"Verify the subscription ID is correct: az account list -o table",
				"Ensure you have access to the subscription",
				"Try switching subscription: az account set --subscription <subscription-id>",
				"Re-login if needed: az login",
			},
		}
	}

	// Resource group not found (exclude DNS zone messages that also mention resource group)
	if (strings.Contains(lowerOutput, "resourcegroupnotfound") ||
		(strings.Contains(lowerOutput, "resource group") && strings.Contains(lowerOutput, "not found"))) &&
		!strings.Contains(lowerOutput, "dns zone") {
		return &AzureErrorInfo{
			ErrorType: "resource_group_not_found",
			Message:   "The specified resource group was not found",
			Remediation: []string{
				"Verify the resource group exists: az group list -o table",
				"Create the resource group if needed: az group create --name <name> --location <location>",
				"Check if CS_CLUSTER_NAME environment variable is set correctly",
			},
		}
	}

	// Quota exceeded
	if strings.Contains(lowerOutput, "quotaexceeded") ||
		strings.Contains(lowerOutput, "quota exceeded") ||
		strings.Contains(lowerOutput, "exceeds quota") {
		return &AzureErrorInfo{
			ErrorType: "quota_exceeded",
			Message:   "Azure resource quota exceeded",
			Remediation: []string{
				"Check your current quota usage: az vm list-usage --location <region> -o table",
				"Request a quota increase through Azure Portal:",
				"  1. Navigate to Subscriptions > Your Subscription > Usage + quotas",
				"  2. Find the resource type and click 'Request Increase'",
				"Consider using a different Azure region with available capacity",
			},
		}
	}

	// Service principal already exists
	if strings.Contains(lowerOutput, "already exists") && strings.Contains(lowerOutput, "service principal") {
		return &AzureErrorInfo{
			ErrorType: "sp_already_exists",
			Message:   "A service principal with this name already exists",
			Remediation: []string{
				"List existing service principals: az ad sp list --display-name <name> -o table",
				"Delete the existing service principal if not needed: az ad sp delete --id <sp-id>",
				"Or use a different name for the new service principal",
			},
		}
	}

	// Invalid client secret or credentials expired
	if strings.Contains(lowerOutput, "invalid_client") ||
		strings.Contains(lowerOutput, "invalid client secret") ||
		strings.Contains(lowerOutput, "credentials have expired") {
		return &AzureErrorInfo{
			ErrorType: "invalid_credentials",
			Message:   "Azure credentials are invalid or have expired",
			Remediation: []string{
				"Re-authenticate with Azure CLI: az login",
				"If using service principal, regenerate the secret:",
				"  az ad sp credential reset --id <sp-id>",
				"Update AZURE_CLIENT_SECRET environment variable if applicable",
			},
		}
	}

	// Azure CLI not logged in
	if strings.Contains(lowerOutput, "please run 'az login'") ||
		strings.Contains(lowerOutput, "not logged in") ||
		strings.Contains(lowerOutput, "no subscription found") {
		return &AzureErrorInfo{
			ErrorType: "not_logged_in",
			Message:   "Azure CLI is not logged in or session has expired",
			Remediation: []string{
				"Login to Azure CLI: az login",
				"For service principal login: az login --service-principal -u <client-id> -p <secret> --tenant <tenant-id>",
				"Verify login status: az account show",
			},
		}
	}

	// DNS zone errors
	if strings.Contains(lowerOutput, "dnszonealreadyexists") ||
		strings.Contains(lowerOutput, "dns zone") && strings.Contains(lowerOutput, "conflict") ||
		strings.Contains(lowerOutput, "dns zone") && strings.Contains(lowerOutput, "not found") ||
		strings.Contains(lowerOutput, "privatednszone") && strings.Contains(lowerOutput, "fail") {
		return &AzureErrorInfo{
			ErrorType: "dns_zone_error",
			Message:   "Azure DNS zone operation failed",
			Remediation: []string{
				"List existing DNS zones: az network dns zone list -o table",
				"List private DNS zones: az network private-dns zone list -o table",
				"Check if a zone with the same name already exists in another resource group",
				"For private DNS zones, verify the VNet link is configured correctly",
				"Delete conflicting DNS zone if it's from a previous test run",
			},
		}
	}

	// Network Security Group errors
	if strings.Contains(lowerOutput, "networksecuritygroup") && strings.Contains(lowerOutput, "fail") ||
		strings.Contains(lowerOutput, "nsg") && strings.Contains(lowerOutput, "rule") && strings.Contains(lowerOutput, "conflict") ||
		strings.Contains(lowerOutput, "securityrule") && strings.Contains(lowerOutput, "fail") {
		return &AzureErrorInfo{
			ErrorType: "network_security_group_error",
			Message:   "Azure Network Security Group operation failed",
			Remediation: []string{
				"List NSGs in the resource group: az network nsg list -g <resource-group> -o table",
				"Check for conflicting security rules: az network nsg rule list --nsg-name <nsg> -g <rg> -o table",
				"Verify NSG rule priorities don't overlap with existing rules",
				"Check if the NSG is associated with the correct subnet",
				"For ARO, ensure the required NSG rules for API server and worker nodes are present",
			},
		}
	}

	// Load balancer errors
	if strings.Contains(lowerOutput, "loadbalancer") && strings.Contains(lowerOutput, "fail") ||
		strings.Contains(lowerOutput, "load balancer") && strings.Contains(lowerOutput, "fail") ||
		strings.Contains(lowerOutput, "backendaddresspool") && strings.Contains(lowerOutput, "fail") ||
		strings.Contains(lowerOutput, "frontendipconfig") && strings.Contains(lowerOutput, "fail") {
		return &AzureErrorInfo{
			ErrorType: "load_balancer_error",
			Message:   "Azure Load Balancer provisioning failed",
			Remediation: []string{
				"Check load balancer status: az network lb list -g <resource-group> -o table",
				"Verify public IP availability: az network public-ip list -g <resource-group> -o table",
				"Azure Standard LB supports up to 300 rules — check current count",
				"Ensure the LB SKU matches the public IP SKU (both must be Standard or Basic)",
				"Check if the backend pool has healthy instances: az network lb address-pool list --lb-name <lb> -g <rg>",
			},
		}
	}

	// Virtual Network errors
	if strings.Contains(lowerOutput, "virtualnetwork") && strings.Contains(lowerOutput, "fail") ||
		strings.Contains(lowerOutput, "vnet") && strings.Contains(lowerOutput, "conflict") ||
		strings.Contains(lowerOutput, "address space") && strings.Contains(lowerOutput, "overlap") ||
		strings.Contains(lowerOutput, "address range") && strings.Contains(lowerOutput, "overlap") ||
		strings.Contains(lowerOutput, "address space") && strings.Contains(lowerOutput, "already") {
		return &AzureErrorInfo{
			ErrorType: "vnet_error",
			Message:   "Azure Virtual Network operation failed",
			Remediation: []string{
				"List VNets in the resource group: az network vnet list -g <resource-group> -o table",
				"Check for address space overlap with existing VNets or peered networks",
				"Verify the CIDR range is valid and not already in use",
				"For VNet peering issues, check peering status: az network vnet peering list --vnet-name <vnet> -g <rg>",
				"Ensure the VNet is in the same region as the cluster",
			},
		}
	}

	// Subnet errors
	if strings.Contains(lowerOutput, "subnetisinuse") ||
		strings.Contains(lowerOutput, "subnet") && strings.Contains(lowerOutput, "already") && strings.Contains(lowerOutput, "associated") ||
		strings.Contains(lowerOutput, "subnet") && strings.Contains(lowerOutput, "not found") ||
		strings.Contains(lowerOutput, "subnet") && strings.Contains(lowerOutput, "delegat") && strings.Contains(lowerOutput, "fail") {
		return &AzureErrorInfo{
			ErrorType: "subnet_error",
			Message:   "Azure Subnet operation failed",
			Remediation: []string{
				"List subnets in the VNet: az network vnet subnet list --vnet-name <vnet> -g <resource-group> -o table",
				"Check if the subnet is already associated with another resource (e.g., NAT gateway, service endpoint)",
				"Verify the subnet has sufficient available IP addresses for the cluster",
				"For delegation conflicts, check existing delegations: az network vnet subnet show --name <subnet> --vnet-name <vnet> -g <rg>",
				"Delete the subnet from a previous failed deployment if applicable",
			},
		}
	}

	return nil
}

// FormatAzureError formats an AzureErrorInfo for display.
// Returns a formatted string with the error message and remediation steps.
func FormatAzureError(info *AzureErrorInfo) string {
	if info == nil {
		return ""
	}

	var result strings.Builder
	fmt.Fprintf(&result, "\n=== Azure Error Detected: %s ===\n", info.Message)
	result.WriteString("\nRemediation steps:\n")
	for _, step := range info.Remediation {
		fmt.Fprintf(&result, "  %s\n", step)
	}
	result.WriteString("\n")

	return result.String()
}

// NetworkErrorInfo contains information about a detected network error and remediation steps.
type NetworkErrorInfo struct {
	ErrorType   string   // Short error type identifier (e.g., "dns_resolution", "connection_refused")
	Message     string   // Human-readable error description
	Remediation []string // Steps to diagnose or fix the error
}

// DetectNetworkError analyzes command output for known network error patterns
// and returns detailed error information with remediation steps.
// Returns nil if no known network error pattern is detected.
//
// This function complements isRetryableKubectlError by providing structured
// diagnostics: while isRetryableKubectlError decides whether to retry,
// DetectNetworkError explains what went wrong and how to fix it.
func DetectNetworkError(output string) *NetworkErrorInfo {
	lowerOutput := strings.ToLower(output)

	// DNS resolution failures
	if strings.Contains(lowerOutput, "no such host") ||
		strings.Contains(lowerOutput, "temporary failure in name resolution") ||
		strings.Contains(lowerOutput, "could not resolve host") ||
		strings.Contains(lowerOutput, "dns lookup failed") ||
		strings.Contains(lowerOutput, "server misbehaving") {
		return &NetworkErrorInfo{
			ErrorType: "dns_resolution",
			Message:   "DNS resolution failed — unable to resolve the target hostname",
			Remediation: []string{
				"Verify the cluster endpoint or API server hostname is correct",
				"Check DNS configuration: cat /etc/resolv.conf",
				"Test DNS resolution: nslookup <hostname> or dig <hostname>",
				"If using a private cluster, ensure DNS forwarding or VPN is active",
				"For Kind clusters, verify Docker networking: docker network ls",
			},
		}
	}

	// Connection refused (target reachable but not listening)
	if strings.Contains(lowerOutput, "connection refused") ||
		strings.Contains(lowerOutput, "was refused") {
		return &NetworkErrorInfo{
			ErrorType: "connection_refused",
			Message:   "Connection refused — the target is reachable but not accepting connections",
			Remediation: []string{
				"Verify the API server or target service is running",
				"Check the port number in the kubeconfig or endpoint URL",
				"For Kind clusters: kind get clusters (verify cluster exists)",
				"Check firewall rules: iptables -L or ufw status",
				"Verify the service is listening: ss -tlnp | grep <port>",
			},
		}
	}

	// Connection timeout (target unreachable)
	if strings.Contains(lowerOutput, "i/o timeout") ||
		strings.Contains(lowerOutput, "connection timed out") ||
		strings.Contains(lowerOutput, "context deadline exceeded") ||
		(strings.Contains(lowerOutput, "dial tcp") && strings.Contains(lowerOutput, "timeout")) {
		return &NetworkErrorInfo{
			ErrorType: "connection_timeout",
			Message:   "Connection timed out — the target is not responding within the deadline",
			Remediation: []string{
				"Verify network connectivity to the target: ping <host> or curl -v <endpoint>",
				"Check firewall rules that may be blocking traffic",
				"For Azure clusters, verify NSG rules allow inbound traffic on the API server port",
				"If behind a proxy, verify proxy configuration: echo $HTTPS_PROXY",
				"Increase --request-timeout if the server is under heavy load",
			},
		}
	}

	// TLS/certificate errors
	if strings.Contains(lowerOutput, "tls handshake timeout") ||
		strings.Contains(lowerOutput, "x509") ||
		(strings.Contains(lowerOutput, "certificate") && (strings.Contains(lowerOutput, "expired") || strings.Contains(lowerOutput, "unknown authority") || strings.Contains(lowerOutput, "not valid") || strings.Contains(lowerOutput, "error") || strings.Contains(lowerOutput, "failed"))) ||
		(strings.Contains(lowerOutput, "tls:") && !strings.Contains(lowerOutput, "details:")) {
		return &NetworkErrorInfo{
			ErrorType: "tls_error",
			Message:   "TLS/certificate error — secure connection could not be established",
			Remediation: []string{
				"Verify the certificate is valid: openssl s_client -connect <host>:<port>",
				"Check if the CA certificate is trusted by the client",
				"For self-signed certificates, ensure the kubeconfig has the correct CA data",
				"Verify system clock is accurate (expired certificates may indicate clock skew)",
				"If using a proxy, check if it's intercepting TLS traffic",
			},
		}
	}

	// Connection reset/dropped
	if strings.Contains(lowerOutput, "connection reset") ||
		strings.Contains(lowerOutput, "broken pipe") ||
		strings.Contains(lowerOutput, "connection lost") ||
		strings.Contains(lowerOutput, "client connection lost") ||
		(strings.Contains(lowerOutput, "eof") && strings.Contains(lowerOutput, "http")) {
		return &NetworkErrorInfo{
			ErrorType: "connection_reset",
			Message:   "Connection was reset or dropped unexpectedly",
			Remediation: []string{
				"This is often transient — retry usually resolves it",
				"Check if the API server is restarting: kubectl get pods -n kube-system",
				"Look for network instability: dmesg | grep -i 'link'",
				"If behind a proxy or load balancer, check its connection timeout settings",
				"For HTTP/2 errors, the API server may have reset the connection under load",
			},
		}
	}

	// API server errors (server-side issues)
	if strings.Contains(lowerOutput, "server unavailable") ||
		strings.Contains(lowerOutput, "service unavailable") ||
		strings.Contains(lowerOutput, "gateway timeout") ||
		strings.Contains(lowerOutput, "too many requests") ||
		strings.Contains(lowerOutput, "internal server error") {
		return &NetworkErrorInfo{
			ErrorType: "api_server_error",
			Message:   "API server returned an error — the server may be overloaded or restarting",
			Remediation: []string{
				"The API server may be temporarily overloaded — wait and retry",
				"Check API server health: kubectl get --raw /healthz",
				"For 'too many requests': reduce concurrent operations or increase API priority",
				"Check API server logs for the root cause",
				"For Kind clusters, verify the host has sufficient resources (CPU, memory)",
			},
		}
	}

	return nil
}

// FormatNetworkError formats a NetworkErrorInfo for display.
// Returns a formatted string with the error message and remediation steps.
func FormatNetworkError(info *NetworkErrorInfo) string {
	if info == nil {
		return ""
	}

	var result strings.Builder
	fmt.Fprintf(&result, "\n=== Network Error Detected: %s ===\n", info.Message)
	result.WriteString("\nDiagnostic steps:\n")
	for _, step := range info.Remediation {
		fmt.Fprintf(&result, "  %s\n", step)
	}
	result.WriteString("\n")

	return result.String()
}

// KubeconfigAuthErrorInfo contains structured diagnostics for authentication
// and authorization failures returned while using a kubeconfig.
type KubeconfigAuthErrorInfo struct {
	ErrorType   string   // Short error type identifier.
	Message     string   // Human-readable error description.
	Remediation []string // Steps to restore access.
}

// DetectKubeconfigAuthError analyzes kubectl or oc output for authentication
// and authorization failures. It deliberately does not classify connectivity
// errors, which are handled by DetectNetworkError.
func DetectKubeconfigAuthError(output string) *KubeconfigAuthErrorInfo {
	lowerOutput := strings.ToLower(output)

	// Expired tokens and client certificates require refreshing the credentials
	// in the kubeconfig rather than changing Kubernetes RBAC.
	if strings.Contains(lowerOutput, "token has expired") ||
		strings.Contains(lowerOutput, "token is expired") ||
		strings.Contains(lowerOutput, "certificate has expired") ||
		(strings.Contains(lowerOutput, "client certificate") && strings.Contains(lowerOutput, "expired")) {
		return &KubeconfigAuthErrorInfo{
			ErrorType: "credentials_expired",
			Message:   "The kubeconfig credentials have expired",
			Remediation: []string{
				"Refresh or regenerate the token or client certificate used by the kubeconfig",
				"For an OpenShift cluster, authenticate again with: oc login <api-url>",
				"For a managed cluster, retrieve a new kubeconfig from the cluster provider",
				"Verify the system clock is correct if a valid certificate is reported as expired",
			},
		}
	}

	// Forbidden responses indicate a valid identity with insufficient RBAC.
	if strings.Contains(lowerOutput, "forbidden") ||
		(strings.Contains(lowerOutput, "cannot ") && strings.Contains(lowerOutput, " resource")) {
		return &KubeconfigAuthErrorInfo{
			ErrorType: "insufficient_permissions",
			Message:   "The authenticated identity is not authorized to perform the requested Kubernetes operation",
			Remediation: []string{
				"Identify the kubeconfig user or service account: kubectl config view --minify",
				"Ask a cluster administrator to grant the required Kubernetes RBAC role or role binding",
				"Confirm the kubeconfig context points to the intended cluster and namespace",
			},
		}
	}

	// Unauthorized responses indicate missing, invalid, or rejected credentials.
	if strings.Contains(lowerOutput, "unauthorized") ||
		strings.Contains(lowerOutput, "authentication required") ||
		strings.Contains(lowerOutput, "invalid bearer token") ||
		strings.Contains(lowerOutput, "provide credentials") {
		return &KubeconfigAuthErrorInfo{
			ErrorType: "authentication_failed",
			Message:   "The kubeconfig credentials were rejected by the Kubernetes API server",
			Remediation: []string{
				"Verify the kubeconfig user, token, or client certificate is valid",
				"Refresh the credentials or retrieve a new kubeconfig from the cluster provider",
				"Confirm the kubeconfig context points to the intended cluster",
			},
		}
	}

	return nil
}

// FormatKubeconfigAuthError formats kubeconfig authentication diagnostics for
// display in dependency and external-cluster validation failures.
func FormatKubeconfigAuthError(info *KubeconfigAuthErrorInfo) string {
	if info == nil {
		return ""
	}

	var result strings.Builder
	fmt.Fprintf(&result, "\n=== Kubeconfig Authentication Error: %s ===\n", info.Message)
	result.WriteString("\nRemediation steps:\n")
	for _, step := range info.Remediation {
		fmt.Fprintf(&result, "  %s\n", step)
	}
	result.WriteString("\n")

	return result.String()
}

// RequireClusterResource skips the test if the CAPI Cluster resource does not exist or is in a Failed phase.
// Use this at the top of verification tests that depend on earlier deployment phases succeeding.
func RequireClusterResource(t *testing.T, kubeContext, namespace, clusterName string) {
	t.Helper()

	output, err := RunCommandQuiet(t, "kubectl", "--context", kubeContext, "-n", namespace, "get", capiClusterResource, clusterName)
	if err != nil {
		errText := strings.ToLower(output + " " + err.Error())
		if strings.Contains(errText, "not found") || strings.Contains(errText, "no resources found") {
			t.Skipf("Cluster resource %q not found in namespace %s (prior deployment phase may have failed)", clusterName, namespace)
		}
		t.Fatalf("Failed to check Cluster resource %q in namespace %s: %v\nOutput: %s", clusterName, namespace, err, output)
	}

	phase, err := GetClusterPhase(t, kubeContext, namespace, clusterName)
	if err == nil && phase == ClusterPhaseFailed {
		t.Skipf("Cluster %q is in Failed phase — skipping (deployment failed in a prior phase)", clusterName)
	}
}

// GetClusterPhase retrieves the current phase of a CAPI Cluster resource.
// Returns the phase string (e.g., "Provisioning", "Provisioned", "Failed") or an error.
// This is useful for checking if a cluster is ready before attempting operations that
// require the cluster to be fully provisioned (like retrieving kubeconfig).
//
// Parameters:
//   - t: testing context
//   - kubeContext: kubectl context to use (e.g., "kind-capz-tests-stage")
//   - namespace: namespace where the Cluster resource is located
//   - clusterName: name of the Cluster resource to check
//
// Returns the phase string or an error if the cluster is not found or the phase cannot be retrieved.
func GetClusterPhase(t *testing.T, kubeContext, namespace, clusterName string) (string, error) {
	t.Helper()

	// Use MonitorCluster to get cluster status via JSON monitoring script
	data, err := MonitorCluster(t, kubeContext, namespace, clusterName)
	if err != nil {
		return "", fmt.Errorf("failed to get cluster phase: %w", err)
	}

	phase := data.Summary.Phase
	if phase == "" {
		return "", fmt.Errorf("cluster phase is empty (cluster may not have status yet)")
	}

	return phase, nil
}

// ClusterPhaseProvisioned is the phase value indicating a cluster is fully provisioned and ready.
const ClusterPhaseProvisioned = "Provisioned"

// ClusterPhaseProvisioning is the phase value indicating a cluster is still being provisioned.
const ClusterPhaseProvisioning = "Provisioning"

// ClusterPhaseFailed is the phase value indicating a cluster provisioning has failed.
const ClusterPhaseFailed = "Failed"

// IsClusterReady checks if a cluster is in the Provisioned phase.
// Returns true if the cluster is ready, false otherwise.
func IsClusterReady(t *testing.T, kubeContext, namespace, clusterName string) bool {
	t.Helper()

	phase, err := GetClusterPhase(t, kubeContext, namespace, clusterName)
	if err != nil {
		return false
	}

	return phase == ClusterPhaseProvisioned
}

// DefaultClusterReadyTimeout is the default timeout for waiting for a cluster to become ready.
const DefaultClusterReadyTimeout = DefaultClusterDeploymentTimeout

// DefaultClusterReadyPollInterval is the default interval between cluster ready checks.
const DefaultClusterReadyPollInterval = 30 * time.Second

// WaitForClusterReady waits for a cluster to reach the Provisioned phase.
// This is useful when you need to wait for a cluster to be fully provisioned before
// performing operations that require the cluster to be ready (like retrieving kubeconfig).
//
// Parameters:
//   - t: testing context
//   - kubeContext: kubectl context to use (e.g., "kind-capz-tests-stage")
//   - namespace: namespace where the Cluster resource is located
//   - clusterName: name of the Cluster resource to check
//   - timeout: maximum time to wait for the cluster to become ready (use 0 for default of 60m)
//
// Returns nil if the cluster becomes ready, or an error if the timeout is reached or the cluster fails.
func WaitForClusterReady(t *testing.T, kubeContext, namespace, clusterName string, timeout time.Duration) error {
	t.Helper()

	if timeout == 0 {
		timeout = DefaultClusterReadyTimeout
	}

	pollInterval := DefaultClusterReadyPollInterval
	startTime := time.Now()

	PrintToTTY("\n=== Waiting for cluster to be ready ===\n")
	PrintToTTY("Cluster: %s | Namespace: %s | Timeout: %v | Poll interval: %v\n\n", clusterName, namespace, timeout, pollInterval)
	t.Logf("Waiting for cluster '%s' in namespace '%s' to be ready (timeout: %v)...", clusterName, namespace, timeout)

	iteration := 0
	for {
		elapsed := time.Since(startTime)
		remaining := timeout - elapsed

		if elapsed > timeout {
			PrintToTTY("\n❌ Timeout waiting for cluster to be ready after %v\n\n", elapsed.Round(time.Second))
			return fmt.Errorf("timeout waiting for cluster '%s' to be ready after %v", clusterName, elapsed.Round(time.Second))
		}

		iteration++

		PrintToTTY("[%d] Checking cluster phase...\n", iteration)

		phase, err := GetClusterPhase(t, kubeContext, namespace, clusterName)
		if err != nil {
			PrintToTTY("[%d] ⚠️  Failed to get cluster phase: %v\n", iteration, err)
			t.Logf("Failed to get cluster phase (iteration %d): %v", iteration, err)
		} else {
			PrintToTTY("[%d] 📊 Cluster phase: %s\n", iteration, phase)
			t.Logf("Cluster phase (iteration %d): %s", iteration, phase)

			switch phase {
			case ClusterPhaseProvisioned:
				PrintToTTY("\n✅ Cluster is ready! (took %v)\n\n", elapsed.Round(time.Second))
				t.Logf("Cluster '%s' is ready (took %v)", clusterName, elapsed.Round(time.Second))
				return nil
			case ClusterPhaseFailed:
				PrintToTTY("\n❌ Cluster provisioning failed!\n\n")
				return fmt.Errorf("cluster '%s' provisioning failed", clusterName)
			}
		}

		// Report progress
		ReportProgress(t, iteration, elapsed, remaining, timeout)

		time.Sleep(pollInterval)
	}
}

// ComponentVersion represents version information for a deployed component.
type ComponentVersion struct {
	Name    string // Component name (e.g., "CAPZ", "ASO")
	Version string // Version string (e.g., "v1.19.0")
	Image   string // Full container image reference
}

// GetDeploymentImage retrieves the container image for a deployment.
// Returns the image reference or an error if the deployment is not found.
func GetDeploymentImage(t *testing.T, kubeContext, namespace, deploymentName string) (string, error) {
	t.Helper()

	output, err := RunCommandQuiet(t, "kubectl", "--context", kubeContext,
		"-n", namespace, "get", "deployment", deploymentName,
		"-o", "jsonpath={.spec.template.spec.containers[0].image}")
	if err != nil {
		return "", fmt.Errorf("failed to get deployment image: %w", err)
	}

	image := strings.TrimSpace(output)
	if image == "" {
		return "", fmt.Errorf("deployment image is empty")
	}

	return image, nil
}

// extractVersionFromImage extracts the version tag from a container image reference.
// For example: "mcr.microsoft.com/oss/azure/capz:v1.19.0" returns "v1.19.0"
// Returns "unknown" if no version tag can be extracted.
func extractVersionFromImage(image string) string {
	// Split by @ for digest references (e.g., image@sha256:...)
	if idx := strings.Index(image, "@"); idx != -1 {
		// Digest-based reference, try to find version before @
		image = image[:idx]
	}

	// Split by : to get the tag
	parts := strings.Split(image, ":")
	if len(parts) >= 2 {
		tag := parts[len(parts)-1]
		// Validate it looks like a version (starts with v or is a number)
		if strings.HasPrefix(tag, "v") || (len(tag) > 0 && tag[0] >= '0' && tag[0] <= '9') {
			return tag
		}
	}

	return "unknown"
}

// GetComponentVersions retrieves version information for key infrastructure components.
// Returns a slice of ComponentVersion with details for each component.
// Components that cannot be queried are included with "unknown" or "not found" versions.
func GetComponentVersions(t *testing.T, kubeContext string) []ComponentVersion {
	t.Helper()

	// Define components to check - these are the key components for CAPI deployment
	// Get namespace configuration
	config := NewTestConfig()

	var versions []ComponentVersion

	for _, ctrl := range config.AllControllers() {
		image, err := GetDeploymentImage(t, kubeContext, ctrl.Namespace, ctrl.DeploymentName)
		if err != nil {
			versions = append(versions, ComponentVersion{
				Name:    ctrl.DisplayName,
				Version: "not found",
				Image:   "N/A",
			})
			continue
		}

		versions = append(versions, ComponentVersion{
			Name:    ctrl.DisplayName,
			Version: extractVersionFromImage(image),
			Image:   image,
		})
	}

	return versions
}

// FormatComponentVersions formats a slice of ComponentVersion for display.
// Returns a formatted string suitable for logging.
// Pass nil for config to omit cluster and Azure settings.
func FormatComponentVersions(versions []ComponentVersion, config *TestConfig) string {
	var result strings.Builder
	writeConfigurationAndRepositories(&result, config, "TESTED CONFIGURATION")

	// Component versions
	result.WriteString("\n=== COMPONENT VERSIONS ===\n\n")

	for _, v := range versions {
		fmt.Fprintf(&result, "%s: %s\n", v.Name, v.Version)
		fmt.Fprintf(&result, "  Image: %s\n", v.Image)
	}

	return result.String()
}

// FormatPreDeploymentSummary formats configuration that is available before
// management-cluster deployment. Controller versions and images are resolved
// from live Deployments later, so they remain in the final component summary.
func FormatPreDeploymentSummary(config *TestConfig) string {
	var result strings.Builder
	writeConfigurationAndRepositories(&result, config, "PRE-DEPLOYMENT CONFIGURATION")
	result.WriteString("\nComponent versions and images: reported after controller deployment.\n")
	return result.String()
}

func writeConfigurationAndRepositories(result *strings.Builder, config *TestConfig, heading string) {
	fmt.Fprintf(result, "\n=== %s ===\n", heading)

	if config != nil {
		// Local Kind cluster (management cluster)
		result.WriteString("\nLocal Kind Cluster:\n")
		fmt.Fprintf(result, "  Management Cluster: %s\n", config.ManagementClusterName)

		// Azure ARO cluster (workload cluster)
		result.WriteString("\nAzure ARO Cluster:\n")
		fmt.Fprintf(result, "  Workload Cluster:   %s\n", config.WorkloadClusterName)
		fmt.Fprintf(result, "  Region:             %s\n", config.Region)
		if config.AzureSubscriptionName != "" {
			fmt.Fprintf(result, "  Subscription:       %s\n", config.AzureSubscriptionName)
		}
		fmt.Fprintf(result, "  Resource Group:     %s\n", config.ResourceGroupName)
		fmt.Fprintf(result, "  OpenShift Version:  %s\n", config.OCPVersion)
		fmt.Fprintf(result, "  MP OCP Version:     %s\n", config.OCPVersionMP)
	}

	// Used repositories
	// First try in-memory registry (works when tests run in same process)
	repos := GetClonedRepositories()
	if len(repos) > 0 {
		result.WriteString("\n=== USED REPOSITORIES ===\n\n")
		for _, repo := range repos {
			fmt.Fprintf(result, "- %s\n", repo.URL)
			fmt.Fprintf(result, "  Branch: %s\n", repo.Branch)
		}
	} else if config != nil && config.RepoURL != "" {
		// Fallback to config values (works across separate test processes)
		result.WriteString("\n=== USED REPOSITORIES ===\n\n")
		fmt.Fprintf(result, "- %s\n", config.RepoURL)
		fmt.Fprintf(result, "  Branch: %s\n", config.RepoBranch)
	}
}

// ValidateYAMLFile validates that a file contains valid YAML.
// Returns an error if the file is empty, unreadable, or contains invalid YAML syntax.
// This is more robust than just checking file size, as it verifies YAML structure.
func ValidateYAMLFile(filePath string) error {
	// Check if file exists
	info, err := os.Stat(filePath)
	if err != nil {
		return fmt.Errorf("file not accessible: %w", err)
	}

	// Check if file is empty
	if info.Size() == 0 {
		return fmt.Errorf("file is empty")
	}

	// Read file contents
	// #nosec G304 - filePath is validated via os.Stat above and comes from test configuration
	data, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("failed to read file: %w", err)
	}

	// Parse YAML to validate syntax
	var content interface{}
	if err := yaml.Unmarshal(data, &content); err != nil {
		return fmt.Errorf("invalid YAML syntax: %w", err)
	}

	// Ensure YAML actually contains data (not just whitespace/comments)
	if content == nil {
		return fmt.Errorf("YAML file contains no data")
	}

	return nil
}

// ExtractNamespaceFromYAML extracts the namespace from the first Kubernetes resource in a YAML file.
// This is used to check if existing generated YAMLs match the current namespace configuration.
func ExtractNamespaceFromYAML(filePath string) (string, error) {
	// #nosec G304 - filePath comes from test configuration
	content, err := os.ReadFile(filePath)
	if err != nil {
		return "", fmt.Errorf("failed to read file: %w", err)
	}

	// Use regex to find first namespace: value in the YAML
	// This handles both single and multi-document YAML files
	re := regexp.MustCompile(`(?m)^\s*namespace:\s*(\S+)`)
	matches := re.FindSubmatch(content)
	if len(matches) < 2 {
		return "", fmt.Errorf("no namespace found in %s", filePath)
	}
	return string(matches[1]), nil
}

// DeploymentState holds information about the deployed test resources.
// This is written to a state file during deployment and read during cleanup
// to ensure the cleanup targets the correct Azure resources.
type DeploymentState struct {
	ResourceGroup            string            `json:"resource_group"`
	ManagementClusterName    string            `json:"management_cluster_name"`
	WorkloadClusterName      string            `json:"workload_cluster_name"`
	WorkloadClusterNamespace string            `json:"workload_cluster_namespace"`
	ClusterNamePrefix        string            `json:"cluster_name_prefix"`
	Region                   string            `json:"region"`
	User                     string            `json:"user"`
	Environment              string            `json:"environment"`
	TestRunID                string            `json:"test_run_id,omitempty"`
	ResourceTags             map[string]string `json:"resource_tags,omitempty"`
	MCEOriginalStates        map[string]bool   `json:"mce_original_states,omitempty"`
}

// legacyDeploymentStateFile is the state-file name used before state files
// became run-scoped. It remains a fallback for existing deployments.
const legacyDeploymentStateFile = ".deployment-state.json"

// DeploymentStateFile is retained for callers that need the legacy filename.
var DeploymentStateFile = legacyDeploymentStateFile

// deploymentStateFilePath returns the state-file path for the current run.
// Prow provides RESOURCEGROUPNAME consistently across its phase invocations;
// local callers can use CS_CLUSTER_NAME or explicitly set DEPLOYMENT_STATE_FILE.
func deploymentStateFilePath() string {
	if path := strings.TrimSpace(os.Getenv("DEPLOYMENT_STATE_FILE")); path != "" {
		return path
	}

	key := strings.TrimSpace(os.Getenv("RESOURCEGROUPNAME"))
	if key == "" {
		key = strings.TrimSpace(os.Getenv("CS_CLUSTER_NAME"))
	}
	if key == "" {
		return legacyDeploymentStateFile
	}

	key = regexp.MustCompile(`[^A-Za-z0-9._-]+`).ReplaceAllString(key, "-")
	key = strings.Trim(key, ".-")
	if key == "" {
		return legacyDeploymentStateFile
	}
	return fmt.Sprintf(".deployment-state-%s.json", key)
}

// deploymentStateFileCandidates returns the preferred run-scoped state file
// followed by the legacy file for backward-compatible resume and cleanup.
func deploymentStateFileCandidates(repoDir string) []string {
	preferred := deploymentStateFilePath()
	if !filepath.IsAbs(preferred) {
		preferred = filepath.Join(repoDir, preferred)
	}
	legacy := filepath.Join(repoDir, legacyDeploymentStateFile)
	if preferred == legacy {
		return []string{preferred}
	}
	return []string{preferred, legacy}
}

func readDeploymentStateFileFromRepo(repoDir string) (string, []byte, error) {
	for _, path := range deploymentStateFileCandidates(repoDir) {
		// #nosec G304 -- candidates are the sanitized run-scoped filename, the
		// explicitly configured state file, or the fixed legacy filename.
		data, err := os.ReadFile(path)
		if err == nil {
			return path, data, nil
		}
		if !os.IsNotExist(err) {
			return path, nil, err
		}
	}
	return "", nil, nil
}

// WriteDeploymentState writes the current deployment configuration to a state file.
// This allows cleanup commands to know which Azure resources were actually created,
// regardless of current environment variables or config defaults.
func WriteDeploymentState(config *TestConfig) error {
	// Preserve data saved by other phases (e.g., MCE original states from phase 03)
	existing, _ := ReadDeploymentState()

	state := DeploymentState{
		ResourceGroup:            config.ResourceGroupName,
		ManagementClusterName:    config.ManagementClusterName,
		WorkloadClusterName:      config.WorkloadClusterName,
		WorkloadClusterNamespace: config.WorkloadClusterNamespace,
		ClusterNamePrefix:        config.ClusterNamePrefix,
		Region:                   config.Region,
		User:                     config.CAPIUser,
		Environment:              config.Environment,
		TestRunID:                config.TestRunID,
		ResourceTags:             config.ResourceTags,
	}

	if existing != nil && len(existing.MCEOriginalStates) > 0 {
		state.MCEOriginalStates = existing.MCEOriginalStates
	}

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal deployment state: %w", err)
	}

	if err := os.WriteFile(deploymentStateFilePath(), data, 0600); err != nil {
		return fmt.Errorf("failed to write deployment state file: %w", err)
	}

	return nil
}

// TagAzureResourceGroup merges ownership tags into the resource group's tags,
// preserving installer metadata such as createdAt and the ARO HCP sweeper tags.
// Returns an error if tagging fails, allowing callers to decide severity.
func TagAzureResourceGroup(t *testing.T, config *TestConfig) error {
	t.Helper()

	if len(config.ResourceTags) == 0 {
		return nil
	}

	resourceGroup := config.ResourceGroupName
	tagPairs := sortedTagPairs(config.ResourceTags, "=")

	// "az group update --tags" replaces the whole tag set. Setting individual
	// tags.<key> paths with --set patches only our keys and keeps the rest.
	// --force-string keeps values such as "123" or "true" as strings.
	args := []string{"group", "update", "--name", resourceGroup, "--force-string", "--set"}
	for _, pair := range tagPairs {
		args = append(args, "tags."+pair)
	}

	if _, err := RunCommandQuiet(t, "az", args...); err != nil {
		return fmt.Errorf("could not tag resource group %s: %w", resourceGroup, err)
	}
	t.Logf("Tagged resource group %s with %d tags", resourceGroup, len(tagPairs))
	return nil
}

// TagAWSCloudFormationStacks tags CloudFormation stacks in the given region with ownership metadata.
// Discovers stacks by name pattern (contains "capa-" or "rosa-") and applies capi-test-* tags
// using the Resource Groups Tagging API (additive, does not replace existing stack tags).
func TagAWSCloudFormationStacks(t *testing.T, config *TestConfig, region string) error {
	t.Helper()

	output, err := RunCommandQuiet(t, "aws", "cloudformation", "describe-stacks",
		"--region", region,
		"--query", "Stacks[?StackStatus=='CREATE_COMPLETE' || StackStatus=='UPDATE_COMPLETE'].{StackName: StackName, StackId: StackId}",
		"--output", "json")
	if err != nil {
		return fmt.Errorf("failed to list CloudFormation stacks: %w", err)
	}

	var stacks []struct {
		StackName string `json:"StackName"`
		StackID   string `json:"StackId"`
	}
	if err := json.Unmarshal([]byte(output), &stacks); err != nil {
		return fmt.Errorf("failed to parse CloudFormation stacks: %w", err)
	}

	var stackARNs []string
	for _, stack := range stacks {
		if !strings.Contains(stack.StackName, "capa-") && !strings.Contains(stack.StackName, "rosa-") {
			continue
		}
		stackARNs = append(stackARNs, stack.StackID)
	}

	if len(stackARNs) == 0 {
		t.Log("No matching CloudFormation stacks found to tag")
		return nil
	}

	tagJSON, err := json.Marshal(config.ResourceTags)
	if err != nil {
		return fmt.Errorf("failed to marshal tags: %w", err)
	}

	args := []string{"resourcegroupstaggingapi", "tag-resources",
		"--region", region,
		"--tags", string(tagJSON),
		"--resource-arn-list"}
	args = append(args, stackARNs...)

	if _, err := RunCommandQuiet(t, "aws", args...); err != nil {
		return fmt.Errorf("failed to tag CloudFormation stacks: %w", err)
	}
	t.Logf("Tagged %d CloudFormation stack(s)", len(stackARNs))
	for _, stack := range stacks {
		if strings.Contains(stack.StackName, "capa-") || strings.Contains(stack.StackName, "rosa-") {
			PrintToTTY("  Tagged CloudFormation stack: %s\n", stack.StackName)
		}
	}
	return nil
}

// TagAWSVPCs tags CAPA-created VPCs in the given region with ownership metadata.
// Discovers VPCs by the exact CAPA ownership tag key for our cluster name.
func TagAWSVPCs(t *testing.T, config *TestConfig, region string) error {
	t.Helper()

	capaTagKey := fmt.Sprintf("sigs.k8s.io/cluster-api-provider-aws/cluster/%s", config.WorkloadClusterName)
	output, err := RunCommandQuiet(t, "aws", "ec2", "describe-vpcs",
		"--region", region,
		"--filters", fmt.Sprintf("Name=tag-key,Values=%s", capaTagKey),
		"--query", "Vpcs[].VpcId",
		"--output", "json")
	if err != nil {
		return fmt.Errorf("failed to list CAPA VPCs: %w", err)
	}

	var vpcIDs []string
	if err := json.Unmarshal([]byte(output), &vpcIDs); err != nil {
		return fmt.Errorf("failed to parse VPC list: %w", err)
	}

	if len(vpcIDs) == 0 {
		t.Log("No CAPA-tagged VPCs found to tag")
		return nil
	}

	args := []string{"ec2", "create-tags",
		"--region", region,
		"--resources"}
	args = append(args, vpcIDs...)
	args = append(args, "--tags")
	for _, pair := range sortedTagPairs(config.ResourceTags, "=") {
		parts := strings.SplitN(pair, "=", 2)
		args = append(args, fmt.Sprintf("Key=%s,Value=%s", parts[0], parts[1]))
	}

	if _, err := RunCommandQuiet(t, "aws", args...); err != nil {
		return fmt.Errorf("failed to tag VPCs: %w", err)
	}
	t.Logf("Tagged %d VPC(s)", len(vpcIDs))
	for _, id := range vpcIDs {
		PrintToTTY("  Tagged VPC: %s\n", id)
	}
	return nil
}

// sortedTagPairs converts a tag map to a sorted slice of "key<sep>value" strings.
// Deterministic ordering ensures reproducible CLI arguments and test logs.
func sortedTagPairs(tags map[string]string, sep string) []string {
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	pairs := make([]string, 0, len(tags))
	for _, k := range keys {
		pairs = append(pairs, fmt.Sprintf("%s%s%s", k, sep, tags[k]))
	}
	return pairs
}

// ReadDeploymentState reads the deployment state from the state file.
// Returns nil if the file doesn't exist (no deployment has been recorded).
func ReadDeploymentState() (*DeploymentState, error) {
	var data []byte
	var err error
	for _, path := range deploymentStateFileCandidates(".") {
		// #nosec G304 -- candidates are the sanitized run-scoped filename, the
		// explicitly configured state file, or the fixed legacy filename.
		data, err = readValidatedStateFile(path, "")
		if err == nil {
			break
		}
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("failed to read deployment state file: %w", err)
		}
	}
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("failed to read deployment state file: %w", err)
		}
		if DeploymentStateFile == legacyDeploymentStateFile {
			return nil, nil // No state file, return nil without error
		}
		data, err = readValidatedStateFile(DeploymentStateFile, legacyDeploymentStateFile)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, nil
			}
			return nil, fmt.Errorf("failed to read deployment state file: %w", err)
		}
	}

	var state DeploymentState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("failed to parse deployment state file: %w", err)
	}

	// Backward compatibility: older state files use "azure_resource_tags" instead of "resource_tags".
	if state.ResourceTags == nil {
		var legacy struct {
			AzureResourceTags map[string]string `json:"azure_resource_tags,omitempty"`
		}
		if err := json.Unmarshal(data, &legacy); err == nil && legacy.AzureResourceTags != nil {
			state.ResourceTags = legacy.AzureResourceTags
		}
	}

	return &state, nil
}

// DeleteDeploymentState removes the deployment state file.
// Called after successful cleanup to indicate no active deployment.
func DeleteDeploymentState() error {
	for _, path := range deploymentStateFileCandidates(".") {
		err := os.Remove(path)
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("failed to delete deployment state file: %w", err)
		}
	}
	for _, path := range legacyDeploymentStatePaths(RunContextFilePath()) {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("failed to delete deployment state file %s: %w", path, err)
		}
	}
	if err := os.Remove(RunContextFilePath()); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to delete run context file: %w", err)
	}
	return nil
}

// CaptureMCEComponentStates queries the current enabled/disabled state of the given MCE components.
// Returns a map of component name to enabled state (true = enabled, false = disabled).
func CaptureMCEComponentStates(t *testing.T, kubeContext string, componentNames []string) (map[string]bool, error) {
	t.Helper()

	states := make(map[string]bool, len(componentNames))
	for _, name := range componentNames {
		status, err := GetMCEComponentStatus(t, kubeContext, name)
		if err != nil {
			return nil, fmt.Errorf("failed to get status for %s: %w", name, err)
		}
		states[name] = status.Enabled
	}
	return states, nil
}

// SaveMCEOriginalStates persists the original MCE component states to the deployment state file.
// If the file already exists, it merges MCE states (existing component entries are not overwritten).
// If the file does not exist, it creates a minimal state file with only MCE data.
func SaveMCEOriginalStates(states map[string]bool) error {
	existing, err := ReadDeploymentState()
	if err != nil {
		return fmt.Errorf("failed to read existing deployment state: %w", err)
	}

	if existing == nil {
		existing = &DeploymentState{}
	}

	if existing.MCEOriginalStates == nil {
		existing.MCEOriginalStates = make(map[string]bool)
	}

	for name, enabled := range states {
		if _, alreadySaved := existing.MCEOriginalStates[name]; !alreadySaved {
			existing.MCEOriginalStates[name] = enabled
		}
	}

	data, err := json.MarshalIndent(existing, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal deployment state: %w", err)
	}

	if err := os.WriteFile(deploymentStateFilePath(), data, 0600); err != nil {
		return fmt.Errorf("failed to write deployment state file: %w", err)
	}

	return nil
}

// orderedMCEComponentNames returns component names with disabled states first,
// then enabled states, sorting each group by name. Disabling components first
// prevents transient violations of MCE's HyperShift/CAPI exclusivity rule.
func orderedMCEComponentNames(states map[string]bool) []string {
	names := make([]string, 0, len(states))
	for name := range states {
		names = append(names, name)
	}

	sort.Slice(names, func(i, j int) bool {
		if states[names[i]] != states[names[j]] {
			return !states[names[i]]
		}
		return names[i] < names[j]
	})

	return names
}

func restoreMCEComponentStates(
	originalStates map[string]bool,
	getCurrentState func(string) (bool, error),
	setState func(string, bool) error,
) (reverted, failed []string) {
	disableFailed := false
	for _, component := range orderedMCEComponentNames(originalStates) {
		originalEnabled := originalStates[component]
		currentEnabled, err := getCurrentState(component)
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s: query failed: %v", component, err))
			if !originalEnabled {
				disableFailed = true
			}
			continue
		}

		if currentEnabled == originalEnabled {
			continue
		}

		if originalEnabled && disableFailed {
			failed = append(failed, fmt.Sprintf("%s: restore skipped because one or more components could not be disabled", component))
			continue
		}

		if err := setState(component, originalEnabled); err != nil {
			failed = append(failed, fmt.Sprintf("%s: revert failed: %v", component, err))
			if !originalEnabled {
				disableFailed = true
			}
			continue
		}

		stateStr := "disabled"
		if originalEnabled {
			stateStr = "enabled"
		}
		reverted = append(reverted, fmt.Sprintf("%s → %s", component, stateStr))
	}

	return reverted, failed
}

// RestoreMCEOriginalStates reads saved MCE component states from the deployment state file
// and reverts any components that have been changed back to their original state.
// Safe for cleanup paths — uses t.Errorf (non-fatal) on revert failures so subsequent steps still run.
func RestoreMCEOriginalStates(t *testing.T, kubeContext string) {
	t.Helper()

	state, err := ReadDeploymentState()
	if err != nil {
		t.Logf("MCE restore: failed to read deployment state: %v", err)
		return
	}

	if state == nil || len(state.MCEOriginalStates) == 0 {
		t.Log("MCE restore: no original states saved, nothing to revert")
		return
	}

	PrintToTTY("\n=== MCE component restore (cleanup) ===\n")

	reverted, failed := restoreMCEComponentStates(
		state.MCEOriginalStates,
		func(component string) (bool, error) {
			current, err := GetMCEComponentStatus(t, kubeContext, component)
			if err != nil {
				return false, err
			}
			return current.Enabled, nil
		},
		func(component string, enabled bool) error {
			return SetMCEComponentState(t, kubeContext, component, enabled)
		},
	)

	if len(reverted) > 0 {
		PrintToTTY("✅ Restored %d MCE component(s): %v\n", len(reverted), reverted)
		t.Logf("MCE restore: reverted %d component(s): %v", len(reverted), reverted)
	} else if len(failed) == 0 {
		PrintToTTY("✅ All MCE components already in original state\n")
	}

	if len(failed) > 0 {
		PrintToTTY("⚠️  Failed to restore %d MCE component(s): %v\n", len(failed), failed)
		t.Errorf("MCE restore: failed to revert %d component(s): %v", len(failed), failed)
	}

	PrintToTTY("\n")
}

// ControllerLogSummary holds summarized log information for a controller.
type ControllerLogSummary struct {
	Name       string   // Controller name (e.g., "CAPZ", "ASO", "CAPI")
	Namespace  string   // Namespace where the controller runs
	Deployment string   // Deployment name
	ErrorCount int      // Number of error log lines
	WarnCount  int      // Number of warning log lines
	Errors     []string // Sample error messages (limited)
	Warnings   []string // Sample warning messages (limited)
	LogFile    string   // Path to saved complete log file
}

// MaxSampleMessages is the maximum number of error/warning messages to keep in summary.
const MaxSampleMessages = 10

// CheckPodsForImagePullErrors checks if any pods in the given namespace have ErrImagePull or
// ImagePullBackOff status. Returns an error describing the affected pods if found, nil otherwise.
func CheckPodsForImagePullErrors(t *testing.T, kubeContext, namespace string) error {
	t.Helper()

	output, err := RunCommandQuiet(t, "kubectl", "--context", kubeContext,
		"-n", namespace, "--request-timeout=10s",
		"get", "pods",
		"-o", "jsonpath={range .items[*]}{.metadata.name}{\"\\t\"}{range .status.containerStatuses[*]}{.state.waiting.reason}{\" \"}{end}{range .status.initContainerStatuses[*]}{.state.waiting.reason}{\" \"}{end}{\"\\n\"}{end}")
	if err != nil {
		//nolint:nilerr // Best-effort check: don't fail readiness loops on transient kubectl errors.
		t.Logf("Warning: skipping image pull error check in namespace %s: %v", namespace, err)
		return nil
	}

	var affectedPods []string
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.Contains(line, "ErrImagePull") || strings.Contains(line, "ImagePullBackOff") {
			parts := strings.SplitN(line, "\t", 2)
			if len(parts) > 0 {
				affectedPods = append(affectedPods, parts[0])
			}
		}
	}

	if len(affectedPods) == 0 {
		return nil
	}

	return fmt.Errorf("pods with image pull errors in namespace %s: %s\n"+
		"Ensure registry credentials are configured (e.g., Docker config for registry.redhat.io)",
		namespace, strings.Join(affectedPods, ", "))
}

// ResolveClusterctlPath finds the clusterctl binary, checking the repo binary first,
// then the system PATH. Returns the resolved path and whether it was found.
func ResolveClusterctlPath(config *TestConfig) (string, bool) {
	repoPath := filepath.Join(config.RepoDir, config.ClusterctlBinPath)
	if FileExists(repoPath) {
		return repoPath, true
	}
	if CommandExists("clusterctl") {
		return "clusterctl", true
	}
	return "", false
}

// GetControllerLogs retrieves logs from a controller deployment.
// Returns the log output or an error if the logs cannot be retrieved.
func GetControllerLogs(t *testing.T, kubeContext, namespace, deploymentName string, tailLines int) (string, error) {
	t.Helper()

	if tailLines <= 0 {
		tailLines = 1000 // Default to last 1000 lines
	}

	output, err := RunCommandQuiet(t, "kubectl", "--context", kubeContext,
		"-n", namespace, "logs",
		fmt.Sprintf("deployment/%s", deploymentName),
		"--all-containers=true",
		fmt.Sprintf("--tail=%d", tailLines))
	if err != nil {
		return "", fmt.Errorf("failed to get logs for %s: %w", deploymentName, err)
	}

	return output, nil
}

// ParseControllerLogs parses log output and counts errors and warnings.
// It looks for common patterns in controller logs to identify issues.
func ParseControllerLogs(logs string) (errors []string, warnings []string) {
	lines := strings.Split(logs, "\n")

	for _, line := range lines {
		lowerLine := strings.ToLower(line)

		// Skip empty lines
		if strings.TrimSpace(line) == "" {
			continue
		}

		// Check for error patterns
		// Common patterns: "level=error", "ERROR", '"level":"error"', "error:"
		if strings.Contains(lowerLine, "level=error") ||
			strings.Contains(lowerLine, `"level":"error"`) ||
			strings.Contains(lowerLine, "\"level\": \"error\"") ||
			(strings.Contains(lowerLine, " error ") && !strings.Contains(lowerLine, "error=nil")) ||
			strings.Contains(lowerLine, "error:") {
			if len(errors) < MaxSampleMessages*2 { // Keep more samples initially, trim later
				errors = append(errors, line)
			}
			continue
		}

		// Check for warning patterns
		// Common patterns: "level=warn", "WARN", '"level":"warn"', "warning:"
		if strings.Contains(lowerLine, "level=warn") ||
			strings.Contains(lowerLine, `"level":"warn"`) ||
			strings.Contains(lowerLine, "\"level\": \"warn\"") ||
			strings.Contains(lowerLine, " warn ") ||
			strings.Contains(lowerLine, "warning:") {
			if len(warnings) < MaxSampleMessages*2 { // Keep more samples initially, trim later
				warnings = append(warnings, line)
			}
		}
	}

	return errors, warnings
}

// SummarizeControllerLogs retrieves and summarizes logs from a controller.
// It returns a ControllerLogSummary with counts and sample messages.
func SummarizeControllerLogs(t *testing.T, kubeContext, namespace, deploymentName, controllerName string) ControllerLogSummary {
	t.Helper()

	summary := ControllerLogSummary{
		Name:       controllerName,
		Namespace:  namespace,
		Deployment: deploymentName,
	}

	logs, err := GetControllerLogs(t, kubeContext, namespace, deploymentName, 5000)
	if err != nil {
		t.Logf("Warning: Could not retrieve logs for %s: %v", controllerName, err)
		return summary
	}

	errors, warnings := ParseControllerLogs(logs)
	summary.ErrorCount = len(errors)
	summary.WarnCount = len(warnings)

	// Keep only MaxSampleMessages samples
	if len(errors) > MaxSampleMessages {
		summary.Errors = errors[:MaxSampleMessages]
	} else {
		summary.Errors = errors
	}

	if len(warnings) > MaxSampleMessages {
		summary.Warnings = warnings[:MaxSampleMessages]
	} else {
		summary.Warnings = warnings
	}

	return summary
}

// SaveControllerLogs saves the complete logs from a controller to a file.
// Returns the path to the saved log file or an error.
func SaveControllerLogs(t *testing.T, kubeContext, namespace, deploymentName, controllerName, outputDir string) (string, error) {
	t.Helper()

	// Get full logs (larger tail for complete history)
	logs, err := GetControllerLogs(t, kubeContext, namespace, deploymentName, 10000)
	if err != nil {
		return "", err
	}

	// Create output directory if it doesn't exist
	if err := os.MkdirAll(outputDir, 0750); err != nil {
		return "", fmt.Errorf("failed to create output directory: %w", err)
	}

	// Generate filename with timestamp
	filename := fmt.Sprintf("%s-%s.log", strings.ToLower(controllerName), time.Now().Format("20060102_150405"))
	logFilePath := fmt.Sprintf("%s/%s", outputDir, filename)

	// Write logs to file
	if err := os.WriteFile(logFilePath, []byte(logs), 0600); err != nil {
		return "", fmt.Errorf("failed to write log file: %w", err)
	}

	return logFilePath, nil
}

// GetAllControllerLogSummaries retrieves log summaries for all key controllers.
// Returns a slice of ControllerLogSummary for CAPI and all infrastructure provider controllers.
func GetAllControllerLogSummaries(t *testing.T, kubeContext string) []ControllerLogSummary {
	t.Helper()

	config := NewTestConfig()

	var summaries []ControllerLogSummary

	for _, ctrl := range config.AllControllers() {
		summary := SummarizeControllerLogs(t, kubeContext, ctrl.Namespace, ctrl.DeploymentName, ctrl.DisplayName)
		summaries = append(summaries, summary)
	}

	return summaries
}

// FormatControllerLogSummaries formats controller log summaries for display.
// Returns a human-readable summary string.
func FormatControllerLogSummaries(summaries []ControllerLogSummary) string {
	var result strings.Builder

	result.WriteString("\n=== CONTROLLER LOG SUMMARY ===\n\n")

	totalErrors := 0
	totalWarnings := 0

	for _, s := range summaries {
		totalErrors += s.ErrorCount
		totalWarnings += s.WarnCount

		// Status indicator
		icon := "✅"
		if s.ErrorCount > 0 {
			icon = "❌"
		} else if s.WarnCount > 0 {
			icon = "⚠️"
		}

		fmt.Fprintf(&result, "%s %s Controller:\n", icon, s.Name)
		fmt.Fprintf(&result, "   Errors: %d | Warnings: %d\n", s.ErrorCount, s.WarnCount)

		if s.LogFile != "" {
			fmt.Fprintf(&result, "   Log file: %s\n", s.LogFile)
		}

		// Show sample error messages
		if len(s.Errors) > 0 {
			result.WriteString("   Sample errors:\n")
			for i, err := range s.Errors {
				if i >= 3 { // Show only first 3 in summary
					fmt.Fprintf(&result, "   ... and %d more errors\n", len(s.Errors)-3)
					break
				}
				// Truncate long lines
				errLine := err
				if len(errLine) > 200 {
					errLine = errLine[:200] + "..."
				}
				fmt.Fprintf(&result, "     - %s\n", errLine)
			}
		}

		result.WriteString("\n")
	}

	// Overall summary
	result.WriteString("─────────────────────────────\n")
	fmt.Fprintf(&result, "Total: %d errors, %d warnings across all controllers\n", totalErrors, totalWarnings)

	if totalErrors > 0 {
		result.WriteString("⚠️  Review controller logs for details on errors.\n")
	} else if totalWarnings > 0 {
		result.WriteString("ℹ️  Some warnings found but no errors.\n")
	} else {
		result.WriteString("✅ All controllers running without errors or warnings.\n")
	}

	return result.String()
}

// SaveAllControllerLogs saves complete logs for all controllers to the specified directory.
// Updates the ControllerLogSummary slice with the saved log file paths.
func SaveAllControllerLogs(t *testing.T, kubeContext, outputDir string, summaries []ControllerLogSummary) []ControllerLogSummary {
	t.Helper()

	config := NewTestConfig()

	// Create a map for quick lookup from display name to controller definition
	controllerMap := make(map[string]ControllerDef)
	for _, ctrl := range config.AllControllers() {
		controllerMap[ctrl.DisplayName] = ctrl
	}

	// Update summaries with log file paths
	for i := range summaries {
		if ctrl, ok := controllerMap[summaries[i].Name]; ok {
			logFile, err := SaveControllerLogs(t, kubeContext, ctrl.Namespace, ctrl.DeploymentName, summaries[i].Name, outputDir)
			if err != nil {
				t.Logf("Warning: Failed to save logs for %s: %v", summaries[i].Name, err)
			} else {
				summaries[i].LogFile = logFile
			}
		}
	}

	return summaries
}

// GetResultsDir returns the appropriate results directory for saving logs.
// It checks TEST_RESULTS_DIR env var first (set by Makefile), then falls back
// to looking for the latest results directory, or creates one if needed.
func GetResultsDir() string {
	// Check for environment variable set by Makefile
	if envDir := os.Getenv("TEST_RESULTS_DIR"); envDir != "" {
		// Normalize path to resolve relative components like ".."
		cleanDir := filepath.Clean(envDir)
		// Ensure directory exists
		if err := os.MkdirAll(cleanDir, 0750); err == nil { // #nosec G703 -- path from trusted TEST_RESULTS_DIR env var set by Makefile
			return cleanDir
		}
	}

	// Check for latest results directory first
	latestDir := "results/latest"
	if DirExists(latestDir) {
		return latestDir
	}

	// Look for any timestamped results directory
	entries, err := os.ReadDir("results")
	if err == nil && len(entries) > 0 {
		// Find the most recent directory
		var latestTimestamp string
		for _, e := range entries {
			if e.IsDir() && e.Name() != "latest" {
				if e.Name() > latestTimestamp {
					latestTimestamp = e.Name()
				}
			}
		}
		if latestTimestamp != "" {
			return fmt.Sprintf("results/%s", latestTimestamp)
		}
	}

	// Create a new results directory with current timestamp
	timestamp := time.Now().Format("20060102_150405")
	newDir := fmt.Sprintf("results/%s", timestamp)
	if err := os.MkdirAll(newDir, 0750); err != nil {
		// Fall back to /tmp if we can't create the directory
		return os.TempDir()
	}

	return newDir
}

// AzureAuthMode represents the method of Azure authentication being used.
type AzureAuthMode string

const (
	// AzureAuthModeServicePrincipal indicates authentication via service principal credentials
	// (AZURE_CLIENT_ID + AZURE_CLIENT_SECRET + AZURE_TENANT_ID).
	AzureAuthModeServicePrincipal AzureAuthMode = "service-principal"

	// AzureAuthModeCLI indicates authentication via Azure CLI (az login).
	AzureAuthModeCLI AzureAuthMode = "cli"

	// AzureAuthModeNone indicates no valid authentication is available.
	AzureAuthModeNone AzureAuthMode = "none"
)

// DetectAzureAuthMode determines which authentication method is available.
// It checks for service principal credentials first (preferred for CI/automation),
// then falls back to Azure CLI authentication.
//
// Service principal authentication requires:
// - AZURE_CLIENT_ID
// - AZURE_CLIENT_SECRET
// - AZURE_TENANT_ID
//
// CLI authentication requires:
// - Successful "az account show" command
func DetectAzureAuthMode(t *testing.T) AzureAuthMode {
	t.Helper()

	// Check for service principal credentials first
	clientID := os.Getenv("AZURE_CLIENT_ID")
	clientSecret := os.Getenv("AZURE_CLIENT_SECRET")
	tenantID := os.Getenv("AZURE_TENANT_ID")

	if clientID != "" && clientSecret != "" && tenantID != "" {
		t.Log("Service principal credentials detected (AZURE_CLIENT_ID, AZURE_CLIENT_SECRET, AZURE_TENANT_ID)")
		return AzureAuthModeServicePrincipal
	}

	// Check if Azure CLI is logged in
	_, err := RunCommandQuiet(t, "az", "account", "show")
	if err == nil {
		t.Log("Azure CLI authentication detected")
		return AzureAuthModeCLI
	}

	return AzureAuthModeNone
}

// HasServicePrincipalCredentials returns true if service principal environment variables are set.
// This is a quick check without validating the credentials.
func HasServicePrincipalCredentials() bool {
	return os.Getenv("AZURE_CLIENT_ID") != "" &&
		os.Getenv("AZURE_CLIENT_SECRET") != "" &&
		os.Getenv("AZURE_TENANT_ID") != ""
}

// ErrServicePrincipalNotFound is wrapped by ValidateServicePrincipalExists only when Azure
// explicitly reports the service principal as missing. Other lookup failures (permissions,
// authentication, network) do not wrap it, so callers can tell absence from "could not verify".
var ErrServicePrincipalNotFound = errors.New("service principal not found")

// ValidateServicePrincipalExists verifies a service principal in the active Azure CLI tenant.
// Authenticate first so fresh CI sessions can query Microsoft Graph. A failed lookup
// is only reported as absence when Azure explicitly identifies a missing resource.
func ValidateServicePrincipalExists(t *testing.T, clientID string) error {
	t.Helper()

	output, err := RunCommandQuiet(t, "az", "ad", "sp", "show", "--id", clientID, "--output", "none")
	if err == nil {
		return nil
	}
	// Message printed by `az ad sp show` for an unknown principal (verified against Azure CLI output).
	if strings.Contains(output, fmt.Sprintf("Resource '%s' does not exist or one of its queried reference-property objects are not present", clientID)) {
		return fmt.Errorf("service principal %s does not exist in Azure AD in the active tenant: %w: %w\n\n"+
			"Verify AZURE_CLIENT_ID and AZURE_TENANT_ID and the active Azure CLI tenant. "+
			"If the service principal was deleted, create a replacement and update the deployment credentials:\n"+
			"  az ad sp create-for-rbac --name <name> --role Contributor --scopes /subscriptions/<subscription-id>", clientID, ErrServicePrincipalNotFound, err)
	}
	return fmt.Errorf("could not verify service principal %s exists in Azure AD: %w\n\n"+
		"Check Azure CLI authentication, Microsoft Graph directory read permissions, and network connectivity. "+
		"This failure does not confirm that the service principal is missing. "+
		"Retry: az ad sp show --id <client-id>", clientID, err)
}

// ValidateServicePrincipalCredentials validates that service principal credentials can authenticate.
// This performs an actual Azure CLI login with the service principal to verify credentials work.
// Returns an error if authentication fails.
func ValidateServicePrincipalCredentials(t *testing.T) error {
	t.Helper()

	if azureLoginDisabled() {
		if _, err := RunCommandQuiet(t, "az", "account", "show"); err != nil {
			return fmt.Errorf("SKIP_AZURE_LOGIN is enabled but Azure CLI has no active session; authenticate with `az login` before running the tests: %w", err)
		}
		t.Log("SKIP_AZURE_LOGIN is enabled; using the existing Azure CLI session without validating service principal credentials")
		return nil
	}

	clientID := os.Getenv("AZURE_CLIENT_ID")
	clientSecret := os.Getenv("AZURE_CLIENT_SECRET")
	tenantID := os.Getenv("AZURE_TENANT_ID")

	if clientID == "" || clientSecret == "" || tenantID == "" {
		return fmt.Errorf("missing service principal credentials: AZURE_CLIENT_ID=%t, AZURE_CLIENT_SECRET=%t, AZURE_TENANT_ID=%t",
			clientID != "", clientSecret != "", tenantID != "")
	}

	// Test login with service principal (using --allow-no-subscriptions in case SP has no subscription access).
	// Write the secret to a temp file and pass via -p @file to keep it out of /proc/*/cmdline.
	t.Log("Validating service principal credentials...")
	secretFile, err := os.CreateTemp("", "az-sp-secret-*")
	if err != nil {
		return fmt.Errorf("failed to create temp file for SP secret: %w", err)
	}
	defer os.Remove(secretFile.Name())
	if _, err := secretFile.WriteString(clientSecret); err != nil {
		_ = secretFile.Close()
		return fmt.Errorf("failed to write SP secret to temp file: %w", err)
	}
	if err := secretFile.Close(); err != nil {
		return fmt.Errorf("failed to close SP secret temp file: %w", err)
	}

	_, err = RunCommandQuiet(t, "az", "login",
		"--service-principal",
		"-u", clientID,
		"-p", "@"+secretFile.Name(),
		"--tenant", tenantID,
		"--allow-no-subscriptions")
	if err != nil {
		return fmt.Errorf("service principal authentication failed: %w\n\n"+
			"Please verify your service principal credentials:\n"+
			"  - AZURE_CLIENT_ID is correct\n"+
			"  - AZURE_CLIENT_SECRET is valid and not expired\n"+
			"  - AZURE_TENANT_ID is correct\n\n"+
			"To regenerate the secret:\n"+
			"  az ad sp credential reset --id <client-id>", err)
	}

	t.Log("Service principal credentials validated successfully")
	return nil
}

// GetAzureAuthDescription returns a human-readable description of the current auth mode.
func GetAzureAuthDescription(mode AzureAuthMode) string {
	switch mode {
	case AzureAuthModeServicePrincipal:
		return "service principal (AZURE_CLIENT_ID/AZURE_CLIENT_SECRET)"
	case AzureAuthModeCLI:
		return "Azure CLI (az login)"
	default:
		return "no authentication"
	}
}

// EnsureAzureCliLogin ensures the Azure CLI has an active login session and
// the correct subscription is selected. If not already logged in, it attempts
// service principal login using AZURE_CLIENT_ID, AZURE_CLIENT_SECRET, and
// AZURE_TENANT_ID env vars. Always sets the active subscription if
// AZURE_SUBSCRIPTION_ID is set, regardless of whether login was needed.
func EnsureAzureCliLogin(t *testing.T) error {
	t.Helper()

	if _, err := RunCommandQuiet(t, "az", "account", "show"); err != nil {
		if azureLoginDisabled() {
			return fmt.Errorf("SKIP_AZURE_LOGIN is enabled but Azure CLI has no active session; authenticate with `az login` before running this operation: %w", err)
		}
		if !HasServicePrincipalCredentials() {
			return fmt.Errorf("azure CLI not logged in and no service principal credentials available (need AZURE_CLIENT_ID, AZURE_CLIENT_SECRET, AZURE_TENANT_ID)")
		}

		clientID := os.Getenv("AZURE_CLIENT_ID")
		clientSecret := os.Getenv("AZURE_CLIENT_SECRET")
		tenantID := os.Getenv("AZURE_TENANT_ID")

		// Write the secret to a temp file and pass via -p @file to keep it out of /proc/*/cmdline.
		t.Log("Azure CLI not logged in, authenticating with service principal...")
		secretFile, fileErr := os.CreateTemp("", "az-sp-secret-*")
		if fileErr != nil {
			return fmt.Errorf("failed to create temp file for SP secret: %w", fileErr)
		}
		defer os.Remove(secretFile.Name())
		if _, fileErr = secretFile.WriteString(clientSecret); fileErr != nil {
			_ = secretFile.Close()
			return fmt.Errorf("failed to write SP secret to temp file: %w", fileErr)
		}
		if fileErr = secretFile.Close(); fileErr != nil {
			return fmt.Errorf("failed to close SP secret temp file: %w", fileErr)
		}

		if _, err := RunCommandQuiet(t, "az", "login",
			"--service-principal",
			"-u", clientID,
			"-p", "@"+secretFile.Name(),
			"--tenant", tenantID,
			"--allow-no-subscriptions"); err != nil {
			return fmt.Errorf("az login with service principal failed: %w", err)
		}
	}

	if subID := os.Getenv("AZURE_SUBSCRIPTION_ID"); subID != "" {
		if _, err := RunCommandQuiet(t, "az", "account", "set", "--subscription", subID); err != nil {
			return fmt.Errorf("az account set --subscription %s failed: %w", subID, err)
		}
	}

	t.Log("Azure CLI authenticated and subscription selected")
	return nil
}

// azureLoginDisabled reports whether callers must avoid invoking `az login`.
// Invalid values are treated as false so the flag is opt-in only.
func azureLoginDisabled() bool {
	disabled, err := strconv.ParseBool(strings.TrimSpace(os.Getenv("SKIP_AZURE_LOGIN")))
	return err == nil && disabled
}

// DeletionResourceStatus holds the status of resources being deleted.
// ARODeletionStatus contains ARO-specific deletion status fields.
type ARODeletionStatus struct {
	ResourceGroup    string
	RGExists         bool
	RGChecked        bool
	RGProvisionState string
	RGError          string // Non-empty when the az CLI check failed (auth, network, etc.)
}

// DeletionResourceStatus represents the status of resources being deleted.
type DeletionResourceStatus struct {
	ClusterExists       bool
	ClusterPhase        string
	ClusterFinalizers   []string
	ControlPlaneKind    string // e.g., "AROControlPlane", "ROSAControlPlane"
	ControlPlaneCount   int
	ControlPlaneReady   bool   // Control plane ready status
	ControlPlaneState   string // Control plane state (e.g., "uninstalling", "deleting")
	MachinePoolCount    int
	Provider            string             // "aro" or "rosa"
	AROProviderSpecific *ARODeletionStatus // Only populated for ARO
}

// GetDeletionResourceStatus retrieves the current status of all resources being deleted.
// This provides a comprehensive view of the deletion progress.
func GetDeletionResourceStatus(t *testing.T, kubeContext, namespace, clusterName, resourceGroup string) DeletionResourceStatus {
	t.Helper()

	config := NewTestConfig()
	status := DeletionResourceStatus{
		Provider: config.InfraProviderName,
	}

	// Declare actualResourceGroup at function scope for ARO provider
	// (populated in data processing block, used in ARO-specific section below)
	actualResourceGroup := ""

	// Use MonitorCluster to get cluster status via JSON monitoring script
	data, err := MonitorCluster(t, kubeContext, namespace, clusterName)
	if err != nil {
		// Check if this is "not found" (deletion complete) vs. a real error
		errMsg := err.Error()
		if strings.Contains(strings.ToLower(errMsg), "not found") ||
			strings.Contains(strings.ToLower(errMsg), "notfound") {
			// Cluster not found - it's been deleted
			status.ClusterExists = false
		} else {
			// Real error (network, auth, etc.) - be conservative and assume cluster still exists
			// This prevents false "deletion complete" on transient errors
			t.Logf("Warning: Error querying cluster status (will retry): %v", err)
			status.ClusterExists = true // Conservative: treat errors as "still exists"
		}
	} else {
		status.ClusterExists = true
		status.ClusterPhase = data.Summary.Phase

		// Query finalizers directly from the cluster resource
		finalizerOutput, finErr := RunCommandQuiet(t, "kubectl", "--context", kubeContext,
			"-n", namespace, "get", capiClusterResource, clusterName,
			"-o", "jsonpath={.metadata.finalizers}",
			"--request-timeout=10s")
		if finErr == nil && strings.TrimSpace(finalizerOutput) != "" {
			raw := strings.TrimSpace(finalizerOutput)
			raw = strings.Trim(raw, "[]")
			if raw != "" {
				for _, f := range strings.Split(raw, ",") {
					f = strings.TrimSpace(f)
					f = strings.Trim(f, "\"")
					if f != "" {
						status.ClusterFinalizers = append(status.ClusterFinalizers, f)
					}
				}
			}
		}

		// Get control plane kind and count from monitoring data
		if data.ControlPlane.Name != "" {
			status.ControlPlaneKind = data.ControlPlane.Kind
			status.ControlPlaneCount = 1
			status.ControlPlaneReady = data.ControlPlane.Ready

			// Get control plane state from JSON (extracted by monitor script)
			// States include: validating, installing, uninstalling, deleting, upgraded, etc.
			if data.ControlPlane.State != nil {
				status.ControlPlaneState = *data.ControlPlane.State
			}
		}

		// Count machine pools
		status.MachinePoolCount = len(data.MachinePools)

		// Populate ARO-specific fields only for ARO provider (only when we have valid data)
		if config.HasProvider("aro") {
			// Extract actual resource group name from infrastructure resources
			// instead of using config (which might be different from what was deployed)
			if status.ClusterExists && len(data.Infrastructure.Resources) > 0 {
				for _, res := range data.Infrastructure.Resources {
					resMap, ok := res.(map[string]interface{})
					if !ok {
						continue
					}
					resource, ok := resMap["resource"].(map[string]interface{})
					if !ok {
						continue
					}
					kind, _ := resource["kind"].(string)
					if kind == "ResourceGroup" {
						name, _ := resource["name"].(string)
						if name != "" {
							actualResourceGroup = name
							break
						}
					}
				}
			}
		}
	}

	if config.HasProvider("aro") {
		// Fall back to config-based name if we couldn't extract it
		if actualResourceGroup == "" && resourceGroup != "" {
			actualResourceGroup = resourceGroup
		}

		if actualResourceGroup != "" {
			aroStatus := &ARODeletionStatus{
				ResourceGroup: actualResourceGroup,
			}

			if CommandExists("az") {
				output, err := RunCommandQuiet(t, "az", "group", "show", "--name", actualResourceGroup,
					"--query", "properties.provisioningState", "-o", "tsv")
				if err == nil && strings.TrimSpace(output) != "" {
					aroStatus.RGExists = true
					aroStatus.RGChecked = true
					aroStatus.RGProvisionState = strings.TrimSpace(output)
				} else if err == nil {
					aroStatus.RGExists = true
					aroStatus.RGChecked = true
					aroStatus.RGProvisionState = "exists"
				} else {
					errOutput := strings.ToLower(output + " " + err.Error())
					if strings.Contains(errOutput, "resourcegroupnotfound") ||
						strings.Contains(errOutput, "could not be found") ||
						(strings.Contains(errOutput, "resource group") && strings.Contains(errOutput, "not found")) {
						aroStatus.RGExists = false
						aroStatus.RGChecked = true
					} else if strings.Contains(errOutput, "deleting") || strings.Contains(errOutput, "deprovisioning") {
						aroStatus.RGExists = true
						aroStatus.RGChecked = true
						aroStatus.RGProvisionState = "Deleting"
					} else {
						t.Logf("Warning: Could not determine Azure RG status: %v", err)
						errMsg := err.Error()
						if len([]rune(errMsg)) > 80 {
							errMsg = string([]rune(errMsg)[:80])
						}
						aroStatus.RGError = errMsg
					}
				}
			} else {
				aroStatus.RGError = "az CLI not available"
			}

			status.AROProviderSpecific = aroStatus
		}
	}

	return status
}

// FormatDeletionProgress formats the deletion status as a human-readable progress report.
func FormatDeletionProgress(status DeletionResourceStatus) string {
	var sb strings.Builder

	// Box width: 61 characters inside the borders
	// Emoji takes 2 visual cells but 4 bytes, so we add 2 to valueWidth for padding
	const labelWidth = 18 // "ROSAControlPlane:" padded (longest control plane name)

	// Helper to format a row with emoji, label, and value
	formatRow := func(emoji, label, value string) string {
		// Layout: "│ " + emoji(2) + " " + label(18) + value(38) + " │"
		// Total: 2 + 2 + 1 + 18 + 38 + 2 = 63, but emoji is 4 bytes so Go sees 65
		const valueWidth = 38
		if len(value) > valueWidth {
			value = value[:valueWidth-3] + "..."
		}
		return fmt.Sprintf("│ %s %-*s%-*s │\n", emoji, labelWidth, label+":", valueWidth, value)
	}

	sb.WriteString("┌─────────────────────────────────────────────────────────────┐\n")
	sb.WriteString("│                     DELETION PROGRESS                       │\n")
	sb.WriteString("├─────────────────────────────────────────────────────────────┤\n")

	// Cluster status
	if status.ClusterExists {
		phase := status.ClusterPhase
		if phase == "" {
			phase = "unknown"
		}
		sb.WriteString(formatRow("🔄", "Cluster", fmt.Sprintf("Deleting (phase: %s)", phase)))
	} else {
		sb.WriteString(formatRow("✅", "Cluster", "Deleted"))
	}

	// Finalizers
	if len(status.ClusterFinalizers) > 0 {
		sb.WriteString(formatRow("🔒", "Finalizers", fmt.Sprintf("%d active", len(status.ClusterFinalizers))))
		for _, f := range status.ClusterFinalizers {
			// Truncate long finalizer names to fit in the box
			if len(f) > 53 {
				f = f[:50] + "..."
			}
			fmt.Fprintf(&sb, "│      - %-53s│\n", f)
		}
	}

	// Control Plane (use dynamic kind name)
	controlPlaneLabel := status.ControlPlaneKind
	if controlPlaneLabel == "" {
		controlPlaneLabel = "ControlPlane"
	}
	if status.ControlPlaneCount > 0 {
		// Show state if available (e.g., "Deleting (uninstalling)")
		if status.ControlPlaneState != "" {
			sb.WriteString(formatRow("🔄", controlPlaneLabel, fmt.Sprintf("Deleting (%s)", status.ControlPlaneState)))
		} else {
			sb.WriteString(formatRow("🔄", controlPlaneLabel, fmt.Sprintf("%d remaining", status.ControlPlaneCount)))
		}
	} else {
		sb.WriteString(formatRow("✅", controlPlaneLabel, "Deleted"))
	}

	// MachinePool
	if status.MachinePoolCount > 0 {
		sb.WriteString(formatRow("🔄", "MachinePool", fmt.Sprintf("%d remaining", status.MachinePoolCount)))
	} else {
		sb.WriteString(formatRow("✅", "MachinePool", "Deleted"))
	}

	if status.AROProviderSpecific != nil {
		aroStatus := status.AROProviderSpecific
		if aroStatus.ResourceGroup != "" {
			if !aroStatus.RGChecked {
				if aroStatus.RGError != "" {
					sb.WriteString(formatRow("⚠️", "Azure RG", fmt.Sprintf("%s (%s)", aroStatus.ResourceGroup, aroStatus.RGError)))
				} else {
					sb.WriteString(formatRow("❓", "Azure RG", fmt.Sprintf("%s (unchecked)", aroStatus.ResourceGroup)))
				}
			} else if aroStatus.RGExists {
				stateInfo := aroStatus.RGProvisionState
				if stateInfo == "" {
					stateInfo = "exists"
				}
				sb.WriteString(formatRow("🔄", "Azure RG", fmt.Sprintf("%s (%s)", aroStatus.ResourceGroup, stateInfo)))
			} else {
				sb.WriteString(formatRow("✅", "Azure RG", "Deleted"))
			}
		}
	}

	sb.WriteString("└─────────────────────────────────────────────────────────────┘\n")

	return sb.String()
}

// ReportDeletionProgress prints the current deletion status to TTY and test log.
func ReportDeletionProgress(t *testing.T, iteration int, elapsed, remaining time.Duration, status DeletionResourceStatus) {
	t.Helper()

	percentage := 0
	total := elapsed + remaining
	if total > 0 {
		percentage = int((float64(elapsed) / float64(total)) * 100)
	}

	PrintToTTY("\n[%d] ⏳ Elapsed: %v | Remaining: %v | Progress: %d%%\n",
		iteration, elapsed.Round(time.Second), remaining.Round(time.Second), percentage)
	PrintToTTY("%s", FormatDeletionProgress(status))

	azureRGStatus := "n/a"
	if status.AROProviderSpecific != nil {
		if !status.AROProviderSpecific.RGChecked {
			if status.AROProviderSpecific.RGError != "" {
				azureRGStatus = "error: " + status.AROProviderSpecific.RGError
			} else {
				azureRGStatus = "unchecked"
			}
		} else if status.AROProviderSpecific.RGExists {
			azureRGStatus = "exists"
		} else {
			azureRGStatus = "deleted"
		}
	}
	t.Logf("Deletion progress: cluster=%v, cp=%s(%d), mp=%d, azureRG=%s",
		status.ClusterExists, status.ControlPlaneKind, status.ControlPlaneCount, status.MachinePoolCount, azureRGStatus)
}

// ============================================================================
// Management Cluster K8s Test Namespace Functions
// ============================================================================

// GetManagementClusterK8sTestNamespaces returns all namespaces created by the test suite, identified by the
// provider-specific test label (e.g., "capz-test=true" for ARO, "capa-test=true" for ROSA).
func GetManagementClusterK8sTestNamespaces(t *testing.T, kubeContext string) ([]string, error) {
	t.Helper()

	config := NewTestConfig()
	labelSelector := fmt.Sprintf("%s=true", config.TestLabelPrefix)

	output, err := RunCommandQuiet(t, "kubectl", "--context", kubeContext,
		"get", "namespaces", "-l", labelSelector,
		"-o", "jsonpath={.items[*].metadata.name}",
		"--request-timeout=10s")
	if err != nil {
		return nil, fmt.Errorf("failed to list test namespaces with label %s: %w", labelSelector, err)
	}

	filtered := filterKubectlWarnings(output)
	if filtered == "" {
		return []string{}, nil
	}

	return strings.Fields(filtered), nil
}

// GetManagementClusterK8sTestNamespaceResources returns a summary of resources remaining in a namespace.
// Queries both built-in resources and CAPI custom resources that are the primary
// inhabitants of workload cluster namespaces.
func GetManagementClusterK8sTestNamespaceResources(t *testing.T, kubeContext, namespace string) (string, error) {
	t.Helper()

	output, err := RunCommandQuiet(t, "kubectl", "--context", kubeContext,
		"-n", namespace, "get",
		"clusters.cluster.x-k8s.io,machinepools.cluster.x-k8s.io,secrets,configmaps,all",
		"--no-headers", "--ignore-not-found", "--request-timeout=10s")
	if err != nil {
		return "", fmt.Errorf("failed to list resources in namespace %s: %w", namespace, err)
	}

	return filterKubectlWarnings(output), nil
}

// filterKubectlWarnings removes kubectl "Warning:" lines from command output
// to prevent them from being misinterpreted as resource names or data.
func filterKubectlWarnings(output string) string {
	var lines []string
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "Warning:") {
			continue
		}
		lines = append(lines, trimmed)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// ============================================================================
// Configuration Validation Functions
// ============================================================================
//
// These functions provide fail-fast validation for configuration values,
// ensuring issues are caught early (in phase 1) rather than during deployment.

// ValidateAzureSubscriptionAccess validates that the Azure subscription is accessible.
// Returns nil if the subscription can be accessed, or an error with remediation guidance.
// This validation ensures the subscription exists and the current credentials have access.
func ValidateAzureSubscriptionAccess(t *testing.T, subscriptionID string) error {
	t.Helper()

	if subscriptionID == "" {
		return fmt.Errorf(
			"AZURE_SUBSCRIPTION_ID is empty\n" +
				"  The subscription ID is required to access Azure resources.\n\n" +
				"  To fix this:\n" +
				"    Option 1: export AZURE_SUBSCRIPTION_ID=<your-subscription-id>\n" +
				"    Option 2: export AZURE_SUBSCRIPTION_ID=$(az account show --query id -o tsv)\n" +
				"    Option 3: Run 'az login' and let the test auto-extract credentials")
	}

	// Check if az CLI is available
	if !CommandExists("az") {
		// Can't validate subscription without az CLI, skip validation
		t.Log("Azure CLI not available, skipping subscription access validation")
		return nil
	}

	// Try to access the subscription
	output, err := RunCommandQuiet(t, "az", "account", "show", "--subscription", subscriptionID, "--query", "state", "-o", "tsv")
	if err != nil {
		// Detect specific Azure error patterns
		if azureErr := DetectAzureError(output + err.Error()); azureErr != nil {
			return fmt.Errorf(
				"azure subscription '%s' is not accessible\n"+
					"  %s\n\n"+
					"  Remediation:\n%s",
				subscriptionID, azureErr.Message, formatRemediationSteps(azureErr.Remediation))
		}

		return fmt.Errorf(
			"azure subscription '%s' is not accessible\n"+
				"  Error: %v\n\n"+
				"  To fix this:\n"+
				"    1. Verify the subscription ID is correct:\n"+
				"       az account list -o table\n"+
				"    2. Ensure you have access to the subscription:\n"+
				"       az account set --subscription %s\n"+
				"    3. Re-authenticate if needed:\n"+
				"       az login",
			subscriptionID, err, subscriptionID)
	}

	state := strings.TrimSpace(output)
	if state != "Enabled" {
		return fmt.Errorf(
			"azure subscription '%s' is in state '%s' (expected: Enabled)\n"+
				"  The subscription must be in 'Enabled' state to create resources.\n\n"+
				"  To fix this:\n"+
				"    1. Check subscription status in Azure Portal\n"+
				"    2. Ensure billing is up to date\n"+
				"    3. Contact your Azure administrator if the subscription is disabled",
			subscriptionID, state)
	}

	return nil
}

// formatRemediationSteps formats a slice of remediation steps as indented lines.
func formatRemediationSteps(steps []string) string {
	var result strings.Builder
	for _, step := range steps {
		fmt.Fprintf(&result, "    %s\n", step)
	}
	return result.String()
}

// azureRegions contains the list of valid Azure regions.
// This is a subset of commonly used regions; the full list is validated via Azure CLI.
var azureRegions = map[string]bool{
	// Americas
	"eastus": true, "eastus2": true, "westus": true, "westus2": true, "westus3": true,
	"centralus": true, "northcentralus": true, "southcentralus": true, "westcentralus": true,
	"canadacentral": true, "canadaeast": true,
	"brazilsouth": true, "brazilsoutheast": true,
	// Europe
	"northeurope": true, "westeurope": true,
	"uksouth": true, "ukwest": true,
	"francecentral": true, "francesouth": true,
	"germanywestcentral": true, "germanynorth": true,
	"switzerlandnorth": true, "switzerlandwest": true,
	"norwayeast": true, "norwaywest": true,
	"swedencentral": true, "swedensouth": true,
	"polandcentral": true,
	// Asia Pacific
	"eastasia": true, "southeastasia": true,
	"australiaeast": true, "australiasoutheast": true, "australiacentral": true,
	"japaneast": true, "japanwest": true,
	"koreacentral": true, "koreasouth": true,
	"centralindia": true, "southindia": true, "westindia": true,
	// Middle East & Africa
	"uaenorth": true, "uaecentral": true,
	"southafricanorth": true, "southafricawest": true,
	"qatarcentral":  true,
	"israelcentral": true,
}

// ValidateAzureRegion validates that the specified Azure region is valid.
// Returns nil if the region is valid, or an error with remediation guidance.
func ValidateAzureRegion(t *testing.T, region string) error {
	t.Helper()

	if region == "" {
		return fmt.Errorf(
			"REGION is empty\n" +
				"  An Azure region is required for resource deployment.\n\n" +
				"  To fix this:\n" +
				"    export REGION=<azure-region>\n\n" +
				"  Common regions: eastus, westus2, uksouth, westeurope, eastasia")
	}

	// Normalize to lowercase for comparison
	normalizedRegion := strings.ToLower(region)

	// Quick check against known regions
	if azureRegions[normalizedRegion] {
		return nil
	}

	// If not in known list, validate via Azure CLI if available
	if CommandExists("az") {
		output, err := RunCommandQuiet(t, "az", "account", "list-locations", "--query", "[?name=='"+normalizedRegion+"'].name", "-o", "tsv")
		if err == nil && strings.TrimSpace(output) == normalizedRegion {
			return nil
		}

		// Get list of available regions for error message
		regionsOutput, _ := RunCommandQuiet(t, "az", "account", "list-locations", "--query", "[].name", "-o", "tsv")
		availableRegions := strings.Split(strings.TrimSpace(regionsOutput), "\n")

		// Find similar regions for suggestions
		suggestions := findSimilarRegions(normalizedRegion, availableRegions)
		suggestionText := ""
		if len(suggestions) > 0 {
			suggestionText = fmt.Sprintf("\n  Did you mean: %s?", strings.Join(suggestions, ", "))
		}

		return fmt.Errorf(
			"REGION '%s' is not a valid Azure region\n"+
				"  The specified region was not found in available Azure locations.%s\n\n"+
				"  To fix this:\n"+
				"    1. List available regions: az account list-locations --query '[].name' -o tsv\n"+
				"    2. Set a valid region: export REGION=<valid-region>\n\n"+
				"  Common regions: eastus, westus2, uksouth, westeurope, eastasia",
			region, suggestionText)
	}

	// Can't validate via CLI, check against known list
	return fmt.Errorf(
		"REGION '%s' is not a recognized Azure region\n"+
			"  The region was not found in the list of known Azure regions.\n\n"+
			"  To fix this:\n"+
			"    1. Verify the region name (case-sensitive, no spaces)\n"+
			"    2. List available regions: az account list-locations --query '[].name' -o tsv\n"+
			"    3. Set a valid region: export REGION=<valid-region>\n\n"+
			"  Common regions: eastus, westus2, uksouth, westeurope, eastasia",
		region)
}

// findSimilarRegions finds regions that are similar to the given input.
// Used to provide "did you mean?" suggestions in error messages.
func findSimilarRegions(input string, regions []string) []string {
	var similar []string
	for _, region := range regions {
		// Simple substring matching
		if strings.Contains(region, input) || strings.Contains(input, region) {
			similar = append(similar, region)
		}
	}
	// Limit to 3 suggestions
	if len(similar) > 3 {
		similar = similar[:3]
	}
	return similar
}

// Timeout validation constants
const (
	// MinDeploymentTimeout is the minimum allowed deployment timeout.
	// Deployments typically take at least 15 minutes, so shorter timeouts are likely errors.
	MinDeploymentTimeout = 15 * time.Minute

	// MaxDeploymentTimeout is the maximum allowed deployment timeout.
	// Timeouts over 3 hours are likely configuration errors.
	MaxDeploymentTimeout = 3 * time.Hour

	// MinASOControllerTimeout is the minimum allowed ASO controller timeout.
	MinASOControllerTimeout = 2 * time.Minute

	// MaxASOControllerTimeout is the maximum allowed ASO controller timeout.
	MaxASOControllerTimeout = 30 * time.Minute
)

// ValidateTimeout validates that a timeout duration is within reasonable bounds.
// Returns nil if the timeout is valid, or an error with remediation guidance.
//
// Parameters:
//   - name: The environment variable name (for error messages)
//   - timeout: The timeout duration to validate
//   - min: Minimum allowed timeout
//   - max: Maximum allowed timeout
func ValidateTimeout(name string, timeout, min, max time.Duration) error {
	if timeout < min {
		return fmt.Errorf(
			"%s '%v' is too short (minimum: %v)\n"+
				"  Timeout values that are too short may cause premature failures\n\n"+
				"  To fix this:\n"+
				"    export %s=%v\n\n"+
				"  The timeout must be at least %v to allow sufficient time for operations",
			name, timeout, min, name, min, min)
	}

	if timeout > max {
		return fmt.Errorf(
			"%s '%v' is too long (maximum: %v)\n"+
				"  Extremely long timeouts may indicate a configuration error\n\n"+
				"  To fix this:\n"+
				"    export %s=%v\n\n"+
				"  If you need a longer timeout, consider investigating why operations are taking so long",
			name, timeout, max, name, max)
	}

	return nil
}

// ValidateClusterDeploymentTimeout validates the CLUSTER_DEPLOYMENT_TIMEOUT configuration.
func ValidateClusterDeploymentTimeout(timeout time.Duration) error {
	return ValidateTimeout("CLUSTER_DEPLOYMENT_TIMEOUT", timeout, MinDeploymentTimeout, MaxDeploymentTimeout)
}

// ValidateClusterDeletionTimeout validates the CLUSTER_DELETION_TIMEOUT configuration.
func ValidateClusterDeletionTimeout(timeout time.Duration) error {
	return ValidateTimeout("CLUSTER_DELETION_TIMEOUT", timeout, MinDeploymentTimeout, MaxDeploymentTimeout)
}

// ValidateDeploymentTimeout validates the DEPLOYMENT_TIMEOUT configuration.
// Deprecated: Use ValidateClusterDeploymentTimeout instead.
func ValidateDeploymentTimeout(timeout time.Duration) error {
	return ValidateTimeout("DEPLOYMENT_TIMEOUT", timeout, MinDeploymentTimeout, MaxDeploymentTimeout)
}

// ValidateASOControllerTimeout validates the ASO_CONTROLLER_TIMEOUT configuration.
// Returns nil if the timeout is within acceptable bounds, or an error with remediation guidance.
func ValidateASOControllerTimeout(timeout time.Duration) error {
	return ValidateTimeout("ASO_CONTROLLER_TIMEOUT", timeout, MinASOControllerTimeout, MaxASOControllerTimeout)
}

// ConfigValidationResult holds the results of a configuration validation.
type ConfigValidationResult struct {
	Variable   string // Environment variable name
	Value      string // Current value (may be masked for secrets)
	IsValid    bool   // Whether the validation passed
	Error      error  // Validation error (nil if valid)
	IsCritical bool   // Whether this is a critical validation (blocks deployment)
	SkipReason string // Reason if validation was skipped
}

// ValidateAllConfigurations performs comprehensive configuration validation.
// This is designed to be called once during phase 1 (Check Dependencies) to catch
// all configuration issues early, before any Azure resources are created.
//
// Returns a slice of ConfigValidationResult with details about each validation.
func ValidateAllConfigurations(t *testing.T, config *TestConfig) []ConfigValidationResult {
	t.Helper()

	var results []ConfigValidationResult

	// Validate RFC 1123 naming compliance
	for _, item := range []struct {
		name  string
		value string
	}{
		{"CAPI_USER", config.CAPIUser},
		{"DEPLOYMENT_ENV", config.Environment},
		{"CS_CLUSTER_NAME", config.ClusterNamePrefix},
		{"WORKLOAD_CLUSTER_NAME", config.WorkloadClusterName},
		{"WORKLOAD_CLUSTER_NAMESPACE", config.WorkloadClusterNamespace},
	} {
		result := ConfigValidationResult{
			Variable:   item.name,
			Value:      item.value,
			IsCritical: true,
		}
		if err := ValidateRFC1123Name(item.value, item.name); err != nil {
			result.IsValid = false
			result.Error = err
		} else {
			result.IsValid = true
		}
		results = append(results, result)
	}

	// Validate Azure-specific naming constraints (only when ARO provider is active)
	if config.HasProvider("aro") {
		// Validate domain prefix length
		domainPrefix := GetDomainPrefix(config.CAPIUser, config.Environment)
		result := ConfigValidationResult{
			Variable:   "Domain Prefix (CAPI_USER-DEPLOYMENT_ENV)",
			Value:      domainPrefix,
			IsCritical: true,
		}
		if err := ValidateDomainPrefix(config.CAPIUser, config.Environment); err != nil {
			result.IsValid = false
			result.Error = err
		} else {
			result.IsValid = true
		}
		results = append(results, result)

		// Validate ExternalAuth ID length
		externalAuthID := GetExternalAuthID(config.ClusterNamePrefix)
		result = ConfigValidationResult{
			Variable:   "ExternalAuth ID (CS_CLUSTER_NAME-ea)",
			Value:      externalAuthID,
			IsCritical: true,
		}
		if err := ValidateExternalAuthID(config.ClusterNamePrefix); err != nil {
			result.IsValid = false
			result.Error = err
		} else {
			result.IsValid = true
		}
		results = append(results, result)

		// Validate Azure region
		result = ConfigValidationResult{
			Variable:   "REGION",
			Value:      config.Region,
			IsCritical: true,
		}
		if err := ValidateAzureRegion(t, config.Region); err != nil {
			result.IsValid = false
			result.Error = err
		} else {
			result.IsValid = true
		}
		results = append(results, result)

		// Validate NAME_PREFIX length (optional — only when set)
		if config.NamePrefix != "" {
			nodePoolName := config.NamePrefix + NodePoolSuffix
			result = ConfigValidationResult{
				Variable:   "NAME_PREFIX (node pool name)",
				Value:      nodePoolName,
				IsCritical: true,
			}
			if err := ValidateNamePrefix(config.NamePrefix); err != nil {
				result.IsValid = false
				result.Error = err
			} else {
				result.IsValid = true
			}
			results = append(results, result)
		}
	}

	resourceGroupResult := ConfigValidationResult{
		Variable:   "RESOURCEGROUPNAME",
		Value:      config.ResourceGroupName,
		IsCritical: true,
	}
	if err := ValidateAzureResourceGroupName(config.ResourceGroupName); err != nil {
		resourceGroupResult.Error = err
		resourceGroupResult.IsValid = false
	} else {
		resourceGroupResult.IsValid = true
	}
	results = append(results, resourceGroupResult)

	// Validate timeout values
	deployTimeoutResult := ConfigValidationResult{
		Variable:   "CLUSTER_DEPLOYMENT_TIMEOUT",
		Value:      config.ClusterDeploymentTimeout.String(),
		IsCritical: false,
	}
	if err := ValidateClusterDeploymentTimeout(config.ClusterDeploymentTimeout); err != nil {
		deployTimeoutResult.IsValid = false
		deployTimeoutResult.Error = err
	} else {
		deployTimeoutResult.IsValid = true
	}
	results = append(results, deployTimeoutResult)

	deletionTimeoutResult := ConfigValidationResult{
		Variable:   "CLUSTER_DELETION_TIMEOUT",
		Value:      config.ClusterDeletionTimeout.String(),
		IsCritical: false,
	}
	if err := ValidateClusterDeletionTimeout(config.ClusterDeletionTimeout); err != nil {
		deletionTimeoutResult.IsValid = false
		deletionTimeoutResult.Error = err
	} else {
		deletionTimeoutResult.IsValid = true
	}
	results = append(results, deletionTimeoutResult)

	asoResult := ConfigValidationResult{
		Variable:   "ASO_CONTROLLER_TIMEOUT",
		Value:      config.ASOControllerTimeout.String(),
		IsCritical: false,
	}
	if err := ValidateASOControllerTimeout(config.ASOControllerTimeout); err != nil {
		asoResult.IsValid = false
		asoResult.Error = err
	} else {
		asoResult.IsValid = true
	}
	results = append(results, asoResult)

	return results
}

// FormatValidationResults formats validation results for display.
// Returns a formatted string suitable for logging or printing to TTY.
func FormatValidationResults(results []ConfigValidationResult) string {
	var sb strings.Builder

	sb.WriteString("\n=== CONFIGURATION VALIDATION RESULTS ===\n\n")

	var criticalErrors, warnings int

	for _, r := range results {
		icon := "✅"
		if !r.IsValid {
			if r.IsCritical {
				icon = "❌"
				criticalErrors++
			} else {
				icon = "⚠️"
				warnings++
			}
		} else if r.SkipReason != "" {
			icon = "⏭️"
		}

		fmt.Fprintf(&sb, "%s %s: %s\n", icon, r.Variable, r.Value)

		if r.SkipReason != "" {
			fmt.Fprintf(&sb, "   Skipped: %s\n", r.SkipReason)
		}

		if r.Error != nil {
			// Indent error message
			errLines := strings.Split(r.Error.Error(), "\n")
			for _, line := range errLines {
				fmt.Fprintf(&sb, "   %s\n", line)
			}
		}
	}

	sb.WriteString("\n─────────────────────────────────────────\n")
	if criticalErrors > 0 {
		fmt.Fprintf(&sb, "❌ %d critical error(s) found - deployment will fail!\n", criticalErrors)
	}
	if warnings > 0 {
		fmt.Fprintf(&sb, "⚠️  %d warning(s) found - review recommended\n", warnings)
	}
	if criticalErrors == 0 && warnings == 0 {
		sb.WriteString("✅ All configuration validations passed\n")
	}

	return sb.String()
}

// =============================================================================
// Cluster Resource Detection Functions
// =============================================================================

// GetExistingClusterNames returns names of all Cluster CRs in the specified namespace.
// Returns an empty slice if no clusters are found or if the Cluster CRD is not installed.
func GetExistingClusterNames(t *testing.T, kubeContext, namespace string) ([]string, error) {
	t.Helper()

	// Get all Cluster resources in the namespace
	output, err := RunCommandQuiet(t, "kubectl", "--context", kubeContext,
		"-n", namespace, "get", capiClusterResource, "-o", "jsonpath={.items[*].metadata.name}")

	if err != nil {
		// Check if the error is because CRD doesn't exist (expected on fresh clusters)
		if strings.Contains(output, "the server doesn't have a resource type") ||
			strings.Contains(output, "No resources found") ||
			strings.Contains(err.Error(), "NotFound") {
			return []string{}, nil
		}
		return nil, fmt.Errorf("failed to list Cluster resources: %w", err)
	}

	// Filter out Kubernetes deprecation warnings (e.g., "Warning: cluster.x-k8s.io/v1beta1
	// Cluster is deprecated") that appear on stderr but get captured by CombinedOutput.
	// Without filtering, these warnings get split by strings.Fields() into tokens
	// that are mistakenly treated as cluster names.
	var filtered []string
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "Warning:") {
			continue
		}
		filtered = append(filtered, line)
	}

	// Parse the space-separated list of cluster names from remaining lines
	cleanOutput := strings.Join(filtered, " ")
	if cleanOutput == "" {
		return []string{}, nil
	}

	names := strings.Fields(cleanOutput)
	return names, nil
}

// CheckForMismatchedClusters checks if any existing Cluster CRs don't match the expected prefix.
// Returns a list of cluster names that don't start with the expected prefix.
// This is used to detect stale Cluster resources from previous configurations (e.g., different CAPI_USER).
func CheckForMismatchedClusters(t *testing.T, kubeContext, namespace, expectedClusterName string) ([]string, error) {
	t.Helper()

	existingClusters, err := GetExistingClusterNames(t, kubeContext, namespace)
	if err != nil {
		return nil, err
	}

	var mismatched []string
	for _, name := range existingClusters {
		// Check if the cluster name matches the expected workload cluster name
		if name != expectedClusterName {
			mismatched = append(mismatched, name)
		}
	}

	return mismatched, nil
}

// FormatMismatchedClustersError formats a user-friendly error message for mismatched clusters.
// This provides clear guidance on how to clean up stale Cluster resources.
func FormatMismatchedClustersError(mismatched []string, expectedClusterName, namespace string) string {
	var sb strings.Builder

	sb.WriteString("\n")
	sb.WriteString("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n")
	sb.WriteString("❌ EXISTING CLUSTER RESOURCES DETECTED\n")
	sb.WriteString("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n\n")

	sb.WriteString("Found existing Cluster CRs that don't match current configuration:\n\n")
	for _, name := range mismatched {
		fmt.Fprintf(&sb, "  • %s\n", name)
	}

	fmt.Fprintf(&sb, "\nCurrent config expects cluster name: %s\n\n", expectedClusterName)

	sb.WriteString("This typically happens when CAPI_USER was changed without cleaning up\n")
	sb.WriteString("the previous cluster resources. Deploying new clusters alongside old ones\n")
	sb.WriteString("can cause conflicts and unexpected behavior.\n\n")

	sb.WriteString("TO CLEAN UP:\n\n")

	// Single cluster cleanup
	if len(mismatched) == 1 {
		fmt.Fprintf(&sb, "  kubectl delete %s %s -n %s\n\n", capiClusterResource, mismatched[0], namespace)
	} else {
		// Multiple clusters
		sb.WriteString("  # Delete specific cluster:\n")
		fmt.Fprintf(&sb, "  kubectl delete %s %s -n %s\n\n", capiClusterResource, mismatched[0], namespace)
		sb.WriteString("  # Or delete all clusters in namespace:\n")
		fmt.Fprintf(&sb, "  kubectl delete %s --all -n %s\n\n", capiClusterResource, namespace)
	}

	sb.WriteString("  # Or use make clean for complete cleanup:\n")
	sb.WriteString("  make clean\n\n")

	sb.WriteString("After cleanup, re-run the tests.\n")
	sb.WriteString("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n")

	return sb.String()
}

// =============================================================================
// MCE (MultiClusterEngine) Helper Functions
// =============================================================================

// IsMCECluster checks if the external cluster has MCE (MultiClusterEngine) installed.
// Returns true if the 'multiclusterengine' resource exists, false otherwise.
func IsMCECluster(t *testing.T, kubeContext string) bool {
	t.Helper()
	_, err := RunCommandQuiet(t, "kubectl", "--context", kubeContext,
		"get", "mce", "multiclusterengine", "-o", "name")
	return err == nil
}

// MCEComponentStatus represents the status of an MCE component
type MCEComponentStatus struct {
	Name    string
	Enabled bool
	Exists  bool
}

// GetMCEComponentStatus retrieves the enabled status of a specific MCE component.
// Returns the component status or an error if the MCE resource cannot be queried.
func GetMCEComponentStatus(t *testing.T, kubeContext, componentName string) (*MCEComponentStatus, error) {
	t.Helper()

	// Query component enabled status using jsonpath
	output, err := RunCommandQuiet(t, "kubectl", "--context", kubeContext,
		"get", "mce", "multiclusterengine", "-o",
		fmt.Sprintf("jsonpath={.spec.overrides.components[?(@.name=='%s')].enabled}", componentName))

	if err != nil {
		return nil, fmt.Errorf("failed to query MCE component status: %w", err)
	}

	status := &MCEComponentStatus{
		Name:   componentName,
		Exists: output != "",
	}

	if output == "true" {
		status.Enabled = true
	}

	return status, nil
}

// SetMCEComponentState sets the enabled state of a specific MCE component.
// This uses jq to transform the components array while preserving other settings.
func SetMCEComponentState(t *testing.T, kubeContext, componentName string, enabled bool) error {
	t.Helper()

	action := "Disabling"
	if enabled {
		action = "Enabling"
	}

	PrintToTTY("%s MCE component: %s\n", action, componentName)
	t.Logf("%s MCE component: %s", action, componentName)

	// Get current MCE resource as JSON
	currentOutput, err := RunCommandQuiet(t, "kubectl", "--context", kubeContext,
		"get", "mce", "multiclusterengine", "-o", "json")
	if err != nil {
		return fmt.Errorf("failed to get MCE resource: %w", err)
	}

	// Build the jq expression to update the specific component
	jqExpr := fmt.Sprintf(
		`.spec.overrides.components | map(if .name == "%s" then .enabled = %t else . end)`,
		componentName, enabled)

	// Use jq to transform the components array
	// #nosec G204 - jq binary with expression built from validated MCE component name, not user input
	jqCmd := exec.Command("jq", "-c", jqExpr)
	jqCmd.Stdin = strings.NewReader(currentOutput)
	transformedBytes, err := jqCmd.Output()
	if err != nil {
		return fmt.Errorf("failed to transform MCE components with jq: %w", err)
	}
	transformed := strings.TrimSpace(string(transformedBytes))

	// Build the patch JSON
	patchJSON := fmt.Sprintf(`{"spec":{"overrides":{"components":%s}}}`, transformed)

	// Apply the patch
	output, err := RunCommand(t, "kubectl", "--context", kubeContext,
		"patch", "mce", "multiclusterengine", "--type=merge", "-p", patchJSON)
	if err != nil {
		return fmt.Errorf("failed to patch MCE resource: %w\nOutput: %s", err, output)
	}

	stateStr := "disabled"
	if enabled {
		stateStr = "enabled"
	}
	PrintToTTY("✅ MCE component %s %s successfully\n", componentName, stateStr)
	t.Logf("MCE component %s %s successfully", componentName, stateStr)
	return nil
}

// EnableMCEComponent enables a specific MCE component.
func EnableMCEComponent(t *testing.T, kubeContext, componentName string) error {
	t.Helper()
	return SetMCEComponentState(t, kubeContext, componentName, true)
}

// WaitForMCEController waits for a controller deployment to become available after MCE enablement.
// Returns nil when the controller is available, or an error if timeout is reached.
func WaitForMCEController(t *testing.T, kubeContext, namespace, deploymentName string, timeout time.Duration) error {
	t.Helper()

	if timeout == 0 {
		timeout = DefaultMCEEnablementTimeout
	}

	pollInterval := 15 * time.Second
	startTime := time.Now()

	PrintToTTY("\n=== Waiting for MCE controller: %s ===\n", deploymentName)
	PrintToTTY("Namespace: %s | Timeout: %v\n\n", namespace, timeout)

	iteration := 0
	for {
		elapsed := time.Since(startTime)

		if elapsed > timeout {
			return fmt.Errorf("timeout waiting for MCE controller %s after %v", deploymentName, elapsed.Round(time.Second))
		}

		iteration++

		// Check if deployment exists and is available
		output, err := RunCommandQuiet(t, "kubectl", "--context", kubeContext,
			"-n", namespace, "get", "deployment", deploymentName,
			"-o", "jsonpath={.status.conditions[?(@.type=='Available')].status}")

		if err != nil {
			PrintToTTY("[%d] Deployment %s not found yet, waiting...\n", iteration, deploymentName)
		} else if strings.TrimSpace(output) == "True" {
			PrintToTTY("✅ MCE controller %s is available! (took %v)\n", deploymentName, elapsed.Round(time.Second))
			return nil
		} else {
			PrintToTTY("[%d] Deployment %s status: %s\n", iteration, deploymentName, strings.TrimSpace(output))
		}

		time.Sleep(pollInterval)
	}
}

const (
	diagnosticVersion      = "v1api20210501preview"
	diagnosticAPIVersion   = "insights.azure.com/" + diagnosticVersion
	diagnosticResource     = "diagnosticsettings.insights.azure.com"
	diagnosticAzureName    = "capi-tests-control-plane-logs"
	diagnosticHubName      = "control-plane-logs"
	diagnosticNamespaceTag = "capi-test-diagnostic-namespace"
)

// Use the persisted run prefix so cleanup can find the CR even without the generated cluster YAML.
func diagnosticSettingName(config *TestConfig) string {
	return diagnosticAzureName + "-" + config.ClusterNamePrefix
}

func diagnosticSettingConfig(t *testing.T) *TestConfig {
	t.Helper()
	config := NewTestConfig()
	if config.InfraProviderName != "aro" {
		t.Skip("Control-plane diagnostic settings apply only to ARO HCP")
	}
	if configError != nil {
		t.Fatalf("configuration initialization failed: %s", *configError)
	}
	SetupKubeconfig(t, config)
	return config
}

func diagnosticKubectl(t *testing.T, config *TestConfig, args ...string) string {
	t.Helper()
	scoped := []string{"--context", config.GetKubeContext(), "-n", config.WorkloadClusterNamespace}
	output, err := RunCommandQuiet(t, "kubectl", append(scoped, args...)...)
	if err != nil {
		t.Fatalf("kubectl %s: %v: %s", args[0], err, output)
	}
	return filterKubectlWarnings(output)
}

func diagnosticAzure(t *testing.T, args ...string) string {
	t.Helper()
	command := append([]string{"monitor", "diagnostic-settings"}, args...)
	output, err := RunCommand(t, "az", append(command, "--only-show-errors")...)
	if err != nil {
		t.Fatalf("reading Azure Monitor diagnostic settings: %v: %s", err, output)
	}
	return output
}

// Resolve the ASO object's Kubernetes name from the CAPI resource, and its Azure ID from ASO status.
// During cleanup either resource can already be gone.
func diagnosticHCP(t *testing.T, config *TestConfig) (string, string) {
	t.Helper()
	owner := diagnosticKubectl(t, config, "get", "arocontrolplanes.controlplane.cluster.x-k8s.io",
		config.GetProvisionedControlPlaneName(), "--ignore-not-found", "-o",
		`jsonpath={.spec.resources[?(@.kind=="HcpOpenShiftCluster")].metadata.name}`)
	if owner == "" {
		return "", ""
	}
	id := diagnosticKubectl(t, config, "get", "hcpopenshiftclusters.redhatopenshift.azure.com", owner,
		"--ignore-not-found", "-o", "jsonpath={.status.id}")
	return owner, id
}

// Use the persisted run identity for globally unique storage and Event Hubs names.
func diagnosticNameSuffix(config *TestConfig) string {
	identity := strings.Join([]string{
		strings.ToLower(config.AzureSubscriptionID), strings.ToLower(config.ResourceGroupName),
		config.ClusterNamePrefix, config.WorkloadClusterNamespace,
	}, "/")
	digest := sha256.Sum256([]byte(identity))
	return fmt.Sprintf("%x", digest[:8])
}

func diagnosticAccountName(config *TestConfig) string {
	return "capidiag" + diagnosticNameSuffix(config)
}

func diagnosticEventHubNamespace(config *TestConfig) string {
	return "capi-eh-" + diagnosticNameSuffix(config)
}

type diagnosticResourceInfo struct {
	ID                string
	ProvisioningState string
	Tags              map[string]string
}

// Both destination resources carry the run tags so retries can safely reuse or delete them.
func findDiagnosticResource(t *testing.T, config *TestConfig, service, kind, name string) *diagnosticResourceInfo {
	t.Helper()
	output, err := RunCommand(t, "az", service, kind, "list", "--subscription", config.AzureSubscriptionID,
		"--resource-group", config.ResourceGroupName, "--query", "[?name=='"+name+"'].{id:id,tags:tags,provisioningState:provisioningState}",
		"--only-show-errors", "-o", "json")
	if err != nil {
		t.Fatalf("looking up diagnostic %s %s %s: %v: %s", service, kind, name, err, output)
	}
	var resources []diagnosticResourceInfo
	if err := json.Unmarshal([]byte(output), &resources); err != nil {
		t.Fatalf("decoding %s %s lookup: %v", service, kind, err)
	}
	if len(resources) == 0 {
		return nil
	}
	resource := &resources[0]
	if resource.ID == "" || resource.Tags[diagnosticNamespaceTag] != config.WorkloadClusterNamespace ||
		resource.Tags["capi-test-run-id"] != config.ClusterNamePrefix {
		t.Fatalf("%s %s %s lacks the expected ownership tags for run %s in namespace %s", service, kind, name, config.ClusterNamePrefix, config.WorkloadClusterNamespace)
	}
	return resource
}
