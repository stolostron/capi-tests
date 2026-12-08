package test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// writeFakeAz installs an az stub that records its arguments (one per line)
// to the returned path and exits with the given code.
func writeFakeAz(t *testing.T, exitCode string) string {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "args")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$AZURE_TAG_ARGS\"\nexit " + exitCode + "\n"
	if err := os.WriteFile(filepath.Join(dir, "az"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AZURE_TAG_ARGS", logPath)
	return logPath
}

// Ownership tagging must patch individual tags: "az group update --tags"
// replaces the tag set and removes the installer's createdAt and sweeper tags.
func TestTagAzureResourceGroupPreservesExistingTags(t *testing.T) {
	logPath := writeFakeAz(t, "0")
	config := &TestConfig{
		ResourceGroupName: "test-rg",
		ResourceTags: map[string]string{
			"capi-test-user":       "test user",
			"capi-test-run-id":     "run-one",
			"capi-test-created-at": "2026-12-08T14:53:00Z",
		},
	}
	if err := TagAzureResourceGroup(t, config); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"group", "update", "--name", "test-rg", "--force-string", "--set",
		"tags.capi-test-created-at=2026-12-08T14:53:00Z",
		"tags.capi-test-run-id=run-one",
		"tags.capi-test-user=test user",
	}
	got := strings.Split(strings.TrimSpace(string(data)), "\n")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ownership tagging must patch individual tags:\ngot  %q\nwant %q", got, want)
	}
	for _, arg := range got {
		if arg == "--tags" {
			t.Fatalf("--tags replaces the whole tag set: %q", got)
		}
	}
}

func TestTagAzureResourceGroupUpdateFailure(t *testing.T) {
	writeFakeAz(t, "1")
	config := &TestConfig{
		ResourceGroupName: "test-rg",
		ResourceTags:      map[string]string{"capi-test-user": "alice"},
	}
	err := TagAzureResourceGroup(t, config)
	if err == nil || !strings.Contains(err.Error(), "could not tag resource group test-rg") {
		t.Fatalf("error = %v; want update failure for test-rg", err)
	}
}

func TestTagAzureResourceGroupEmptyTagsSkipsAzure(t *testing.T) {
	logPath := writeFakeAz(t, "0")
	if err := TagAzureResourceGroup(t, &TestConfig{ResourceGroupName: "test-rg"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("empty tags must not invoke Azure CLI: stat error = %v", err)
	}
}
