package test

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestDeployment_00_CreateNamespace creates the workload cluster namespace before deploying resources.
// The namespace is unique per test run (prefix + timestamp) to allow parallel test runs
// and easy cleanup. This namespace is where CAPI CRs (Cluster, AROControlPlane, MachinePool)
// are deployed, which then create Azure resources.
func TestDeployment_00_CreateNamespace(t *testing.T) {
	// Check if config initialization failed
	if configError != nil {
		t.Fatalf("Configuration initialization failed: %s", *configError)
	}

	config := NewTestConfig()

	// Set KUBECONFIG for external cluster mode
	SetupKubeconfig(t, config)

	context := config.GetKubeContext()

	PrintTestHeader(t, "TestDeployment_00_CreateNamespace",
		fmt.Sprintf("Create test namespace: %s", config.WorkloadClusterNamespace))

	PrintToTTY("\n=== Creating test namespace ===\n")
	PrintToTTY("Namespace: %s\n", config.WorkloadClusterNamespace)
	PrintToTTY("Context: %s\n\n", context)

	// Check if namespace already exists
	_, err := RunCommandQuiet(t, "kubectl", "--context", context, "get", "namespace", config.WorkloadClusterNamespace)
	if err == nil {
		PrintToTTY("✅ Namespace '%s' already exists\n\n", config.WorkloadClusterNamespace)
		t.Logf("Namespace '%s' already exists", config.WorkloadClusterNamespace)
		return
	}

	// Create the namespace
	PrintToTTY("Creating namespace '%s'...\n", config.WorkloadClusterNamespace)
	output, err := RunCommand(t, "kubectl", "--context", context, "create", "namespace", config.WorkloadClusterNamespace)
	if err != nil {
		PrintToTTY("❌ Failed to create namespace: %v\n", err)
		t.Fatalf("Failed to create namespace '%s': %v\nOutput: %s", config.WorkloadClusterNamespace, err, output)
	}

	PrintToTTY("✅ Namespace '%s' created successfully\n\n", config.WorkloadClusterNamespace)
	t.Logf("Created namespace: %s", config.WorkloadClusterNamespace)

	// Add labels for easy identification and cleanup
	PrintToTTY("Adding labels to namespace...\n")
	_, err = RunCommand(t, "kubectl", "--context", context, "label", "namespace", config.WorkloadClusterNamespace,
		fmt.Sprintf("%s=true", config.TestLabelPrefix),
		fmt.Sprintf("%s-prefix=%s", config.TestLabelPrefix, GetEnvOrDefault("WORKLOAD_CLUSTER_NAMESPACE_PREFIX", config.TestLabelPrefix)),
		"--overwrite")
	if err != nil {
		PrintToTTY("⚠️  Failed to add labels (non-fatal): %v\n", err)
		t.Logf("Warning: failed to add labels to namespace: %v", err)
	} else {
		PrintToTTY("✅ Labels added to namespace\n\n")
	}
}

// TestDeployment_01_CheckExistingClusters checks for existing Cluster CRs that don't match current config.
// This fail-fast check prevents deploying new clusters alongside stale resources from previous
// configurations (e.g., when CAPI_USER was changed without cleanup).
func TestDeployment_01_CheckExistingClusters(t *testing.T) {
	config := NewTestConfig()

	// Set KUBECONFIG for external cluster mode
	SetupKubeconfig(t, config)

	context := config.GetKubeContext()

	PrintToTTY("\n=== Checking for existing Cluster resources ===\n")
	PrintToTTY("Namespace: %s\n", config.WorkloadClusterNamespace)
	PrintToTTY("Expected cluster name: %s\n\n", config.WorkloadClusterName)

	// Check for existing clusters that don't match current config
	mismatched, err := CheckForMismatchedClusters(t, context, config.WorkloadClusterNamespace, config.WorkloadClusterName)
	if err != nil {
		// Non-fatal: log warning and continue if check fails
		// This allows tests to proceed on clusters without CAPI installed
		PrintToTTY("⚠️  Could not check existing clusters: %v\n", err)
		t.Logf("Warning: Could not check existing clusters: %v", err)
		PrintToTTY("Continuing with deployment...\n\n")
		return
	}

	// Also get all existing clusters for informational purposes
	existing, _ := GetExistingClusterNames(t, context, config.WorkloadClusterNamespace)
	if len(existing) > 0 {
		PrintToTTY("Found %d existing Cluster resource(s):\n", len(existing))
		for _, name := range existing {
			if name == config.WorkloadClusterName {
				PrintToTTY("  ✅ %s (matches current config)\n", name)
			} else {
				PrintToTTY("  ❌ %s (does NOT match current config)\n", name)
			}
		}
		PrintToTTY("\n")
	} else {
		PrintToTTY("✅ No existing Cluster resources found\n\n")
	}

	// Fail if there are mismatched clusters
	if len(mismatched) > 0 {
		errorMsg := FormatMismatchedClustersError(mismatched, config.WorkloadClusterName, config.WorkloadClusterNamespace)
		PrintToTTY("%s", errorMsg)

		t.Fatalf("Mismatched Cluster CRs found. Clean up existing clusters before deploying.\n"+
			"Found %d cluster(s) not matching expected name '%s': %v",
			len(mismatched), config.WorkloadClusterName, mismatched)
	}

	PrintToTTY("✅ All existing clusters match current configuration\n\n")
}

// TestDeployment_ApplyResources tests applying generated resources to the cluster
func TestDeployment_ApplyResources(t *testing.T) {

	config := NewTestConfig()

	// Set KUBECONFIG for external cluster mode
	SetupKubeconfig(t, config)

	outputDir := filepath.Join(config.RepoDir, config.GetOutputDirName())

	if !DirExists(outputDir) {
		PrintToTTY("⚠️  Output directory does not exist: %s\n", outputDir)
		t.Skipf("Output directory does not exist: %s", outputDir)
	}

	PrintToTTY("\n=== Applying Kubernetes resources ===\n")

	// Get files to apply (provider-specific YAML files)
	expectedFiles := config.GetExpectedFiles()

	// Set kubectl context
	context := config.GetKubeContext()

	// Verify cluster is healthy before applying resources
	// This addresses connection issues after long controller startup periods (issue #265)
	if err := WaitForClusterHealthy(t, context, DefaultHealthCheckTimeout); err != nil {
		t.Fatalf("Cluster health check failed: %v", err)
	}

	for _, file := range expectedFiles {
		filePath := filepath.Join(outputDir, file)
		if !FileExists(filePath) {
			PrintToTTY("❌ Cannot apply missing file: %s\n", file)
			t.Errorf("Cannot apply missing file: %s", file)
			continue
		}

		PrintToTTY("Applying resource file: %s...\n", file)
		t.Logf("Applying resource file: %s", file)

		// Use ApplyWithRetry to handle transient connection issues
		if err := ApplyWithRetry(t, context, filePath, DefaultApplyMaxRetries); err != nil {
			PrintToTTY("❌ Failed to apply %s: %v\n", file, err)
			t.Errorf("Failed to apply %s: %v", file, err)
			continue
		}
	}

	PrintToTTY("\n=== Resource application complete ===\n\n")
}

// TestDeployment_ApplyCredentialsYAML tests applying credentials.yaml to the cluster
// TestDeployment_ApplyClusterYAMLs tests applying all cluster YAML files in order.
// This applies all files returned by GetExpectedFiles() which is provider-aware
// (ARO: credentials.yaml, aro.yaml | ROSA: secrets.yaml, is.yaml, rosa.yaml).
func TestDeployment_ApplyClusterYAMLs(t *testing.T) {
	config := NewTestConfig()

	// Set KUBECONFIG for external cluster mode
	SetupKubeconfig(t, config)

	outputDir := filepath.Join(config.RepoDir, config.GetOutputDirName())

	if !DirExists(outputDir) {
		PrintToTTY("⚠️  Output directory does not exist: %s\n\n", outputDir)
		t.Skipf("Output directory does not exist: %s", outputDir)
	}

	context := config.GetKubeContext()

	// Verify cluster is healthy before applying resources
	// This addresses connection issues after long controller startup periods (issue #265)
	if err := WaitForClusterHealthy(t, context, DefaultHealthCheckTimeout); err != nil {
		t.Fatalf("Cluster health check failed: %v", err)
	}

	// Get all expected files for this provider (order matters!)
	expectedFiles := config.GetExpectedFiles()

	PrintToTTY("\n=== Applying Cluster YAML Files ===\n")
	PrintToTTY("Provider: %s\n", config.InfraProviderName)
	PrintToTTY("Files to apply: %v\n", expectedFiles)
	PrintToTTY("Output directory: %s\n", outputDir)
	PrintToTTY("Context: %s\n", context)
	PrintToTTY("Namespace: %s\n\n", config.WorkloadClusterNamespace)
	t.Logf("Applying %d YAML files for provider %s", len(expectedFiles), config.InfraProviderName)

	// Apply each file in order
	for i, file := range expectedFiles {
		filePath := filepath.Join(outputDir, file)

		if !FileExists(filePath) {
			PrintToTTY("❌ %s not found at %s\n\n", file, filePath)
			t.Fatalf("%s not found at %s.\n\n"+
				"This file should be generated by TestInfrastructure_GenerateResources.\n\n"+
				"To regenerate infrastructure files:\n"+
				"  go test -v ./test -run TestInfrastructure_GenerateResources",
				file, filePath)
		}

		if config.HasProvider("aro") && file == config.ClusterYAML {
			LogGeneratedResourceGroup(t, config.ResourceGroupName, filePath)
		}

		PrintToTTY("[%d/%d] Applying %s...\n", i+1, len(expectedFiles), file)
		t.Logf("Applying %s (%d/%d)", file, i+1, len(expectedFiles))

		// Use ApplyWithRetry to handle transient connection issues
		if err := ApplyWithRetry(t, context, filePath, DefaultApplyMaxRetries); err != nil {
			PrintToTTY("❌ Failed to apply %s: %v\n\n", file, err)
			t.Fatalf("Failed to apply %s: %v", file, err)
		}

		PrintToTTY("✅ Successfully applied %s\n\n", file)
		t.Logf("Successfully applied %s", file)
	}

	PrintToTTY("✅ All %d YAML files applied successfully\n\n", len(expectedFiles))
	t.Logf("All %d YAML files applied successfully", len(expectedFiles))
}

// TestDeployment_TagAzureResources tags all Azure resources created by the deployment
// with ownership metadata for parallel run cleanup. Tags the resource group (ARM tags)
// and Azure AD Applications/Service Principals (Microsoft Graph tags).
//
// Runs immediately after CR apply (before credential validation and monitoring) so that
// even killed or interrupted test runs leave tagged resources traceable to their owner.
// Phase 04 defers tagging when ASO has not created the RG yet; this test polls for the
// RG to appear so the tag is applied as soon as possible after CRs land.
//
// Non-fatal: failures are logged as warnings since tagging is for cleanup convenience only.
func TestDeployment_TagAzureResources(t *testing.T) {
	config := NewTestConfig()

	if config.InfraProviderName != "aro" {
		t.Skipf("Azure resource tagging only applies to ARO provider")
		return
	}

	if err := EnsureAzureCliLogin(t); err != nil {
		t.Logf("Warning: Azure CLI auth unavailable for resource tagging: %v — resources will be created without tags", err)
		return
	}

	PrintToTTY("\n=== Tagging Azure Resources ===\n")

	// Wait for the resource group to be created by ASO (triggered by CAPZ reconciliation).
	// The RG is created asynchronously after CRs are applied, typically within a few minutes.
	rgTimeout, err := time.ParseDuration(GetEnvOrDefault("AZURE_RG_CREATION_TIMEOUT", "10m"))
	if err != nil {
		t.Logf("Warning: invalid AZURE_RG_CREATION_TIMEOUT format, using default 10m: %v", err)
		rgTimeout = 10 * time.Minute
	}
	rgPollInterval, err := time.ParseDuration(GetEnvOrDefault("AZURE_RG_POLL_INTERVAL", "15s"))
	if err != nil {
		t.Logf("Warning: invalid AZURE_RG_POLL_INTERVAL format, using default 15s: %v", err)
		rgPollInterval = 15 * time.Second
	}
	rgStart := time.Now()
	rgExists := false

	PrintToTTY("Waiting for resource group %s to be created by ASO...\n", config.ResourceGroupName)
	for time.Since(rgStart) < rgTimeout {
		_, err := RunCommandQuiet(t, "az", "group", "show", "--name", config.ResourceGroupName)
		if err == nil {
			rgExists = true
			PrintToTTY("✅ Resource group %s exists (waited %v)\n", config.ResourceGroupName, time.Since(rgStart).Round(time.Second))
			break
		}
		PrintToTTY("⏳ Resource group not yet created (elapsed %v)\n", time.Since(rgStart).Round(time.Second))
		time.Sleep(rgPollInterval)
	}

	if !rgExists {
		t.Logf("Warning: resource group %s not created within %v, skipping tagging", config.ResourceGroupName, rgTimeout)
		PrintToTTY("⚠️  Resource group not created within %v, skipping tagging\n\n", rgTimeout)
		return
	}

	PrintToTTY("Tagging resource group %s...\n", config.ResourceGroupName)
	if err := TagAzureResourceGroup(t, config); err != nil {
		t.Logf("Warning: failed to tag resource group: %v", err)
	}
	tagAzureADApplications(t, config)
	tagAzureServicePrincipals(t, config)

	PrintToTTY("✅ Azure resource tagging completed\n\n")
}

// TestDeployment_ProviderCredentialsConfigured validates that provider credential secrets
// are properly configured after applying YAML files.
// Both ARO and ROSA use namespace-scoped credentials, so no controller restart is needed.
func TestDeployment_ProviderCredentialsConfigured(t *testing.T) {
	config := NewTestConfig()

	// Set KUBECONFIG for external cluster mode
	SetupKubeconfig(t, config)

	context := config.GetKubeContext()

	// Check if any provider has credential secrets to validate
	hasCredentials := false
	for _, p := range config.InfraProviders {
		if p.CredentialSecret != nil {
			hasCredentials = true
			break
		}
	}
	if !hasCredentials {
		t.Skip("No provider credential secrets to validate")
	}

	PrintTestHeader(t, "TestDeployment_ProviderCredentialsConfigured",
		"Validate provider credential secrets are configured")

	for _, provider := range config.InfraProviders {
		if provider.CredentialSecret == nil {
			continue
		}

		cred := provider.CredentialSecret

		// Resolve dynamic placeholders in secret name and namespace
		secretName := strings.ReplaceAll(cred.Name, "{WORKLOAD_CLUSTER_NAME}", config.WorkloadClusterName)
		if err := ValidateRFC1123Name(secretName, "credential secret name"); err != nil {
			t.Fatalf("Invalid credential secret name after substitution: %v", err)
		}
		secretNamespace := strings.ReplaceAll(cred.Namespace, "{WORKLOAD_CLUSTER_NAMESPACE}", config.WorkloadClusterNamespace)
		secretNamespace = strings.ReplaceAll(secretNamespace, "{INFRA_PROVIDER_NAMESPACE}", provider.Controllers[0].Namespace)
		if err := ValidateRFC1123Name(secretNamespace, "credential secret namespace"); err != nil {
			t.Fatalf("Invalid credential secret namespace after substitution: %v", err)
		}

		t.Run(provider.Name, func(t *testing.T) {
			PrintToTTY("\n=== Validating %s credentials configuration ===\n", provider.Name)
			PrintToTTY("Namespace: %s\n", secretNamespace)
			PrintToTTY("Secret: %s\n\n", secretName)

			// Check if secret exists
			PrintToTTY("Checking if %s secret exists...\n", secretName)
			_, err := RunCommandQuiet(t, "kubectl", "--context", context, "-n", secretNamespace,
				"get", "secret", secretName)
			if err != nil {
				PrintToTTY("❌ Secret '%s' not found in %s namespace\n", secretName, secretNamespace)
				PrintToTTY("\nThe YAML generation did not create the credentials secret.\n")
				PrintToTTY("Please check that TestDeployment_ApplyClusterYAMLs completed successfully.\n\n")
				t.Fatalf("%s secret not found: %v", secretName, err)
			}
			PrintToTTY("✅ Secret exists\n\n")

			PrintToTTY("Checking credential fields in secret...\n")
			var missingFields []string

			for _, field := range cred.RequiredFields {
				output, err := RunCommandQuiet(t, "kubectl", "--context", context, "-n", secretNamespace,
					"get", "secret", secretName,
					"-o", fmt.Sprintf("jsonpath={.data.%s}", field))

				if err != nil || strings.TrimSpace(output) == "" {
					missingFields = append(missingFields, field)
					PrintToTTY("  ❌ %s: MISSING or EMPTY\n", field)
				} else {
					PrintToTTY("  ✅ %s: configured\n", field)
				}
			}

			if len(missingFields) > 0 {
				PrintToTTY("\n❌ %s credentials validation FAILED\n", provider.Name)
				PrintToTTY("Missing fields: %v\n\n", missingFields)
				t.Fatalf("%s credentials not configured: missing %v", provider.Name, missingFields)
			}

			PrintToTTY("\n✅ %s credentials validation PASSED\n\n", provider.Name)
			t.Logf("%s credentials are properly configured", provider.Name)
		})
	}
}

// TestDeployment_MonitorCluster tests monitoring the ARO cluster deployment
func TestDeployment_MonitorCluster(t *testing.T) {

	PrintToTTY("\n=== Starting Cluster Monitoring Test ===\n")

	config := NewTestConfig()

	// Set KUBECONFIG for external cluster mode
	SetupKubeconfig(t, config)

	PrintToTTY("Checking prerequisites...\n")
	if !DirExists(config.RepoDir) {
		PrintToTTY("⚠️  Repository not cloned yet at %s\n", config.RepoDir)
		t.Skipf("Repository not cloned yet at %s", config.RepoDir)
	}
	PrintToTTY("✅ Repository directory exists: %s\n", config.RepoDir)

	clusterctlPath := filepath.Join(config.RepoDir, config.ClusterctlBinPath)

	// If clusterctl binary doesn't exist, try to use system clusterctl
	PrintToTTY("Looking for clusterctl binary...\n")
	if !FileExists(clusterctlPath) {
		t.Logf("clusterctl binary not found at %s, checking system PATH", clusterctlPath)
		PrintToTTY("clusterctl binary not found at %s, checking system PATH...\n", clusterctlPath)
		if CommandExists("clusterctl") {
			clusterctlPath = "clusterctl"
			PrintToTTY("✅ Using clusterctl from system PATH\n")
		} else {
			PrintToTTY("❌ clusterctl not found in system PATH\n")
			t.Skipf("clusterctl not found")
		}
	} else {
		PrintToTTY("✅ Found clusterctl at: %s\n", clusterctlPath)
	}

	context := config.GetKubeContext()

	// First, check if cluster resource exists
	// Use the provisioned cluster name from the cluster YAML, not WORKLOAD_CLUSTER_NAME
	provisionedClusterName := config.GetProvisionedClusterName()
	PrintToTTY("\n=== Monitoring cluster deployment ===\n")
	PrintToTTY("Cluster: %s\n", provisionedClusterName)
	PrintToTTY("Namespace: %s\n", config.WorkloadClusterNamespace)
	PrintToTTY("Context: %s\n", context)
	PrintToTTY("\nChecking if cluster resource exists...\n")
	t.Logf("Checking for cluster resource: %s (namespace: %s)", provisionedClusterName, config.WorkloadClusterNamespace)

	output, err := RunCommand(t, "kubectl", "--context", context, "-n", config.WorkloadClusterNamespace, "get", capiClusterResource, provisionedClusterName)
	if err != nil {
		PrintToTTY("⚠️  Cluster resource not found (may not be deployed yet)\n\n")
		t.Skipf("Cluster resource not found (may not be deployed yet): %v", err)
	}

	PrintToTTY("✅ Cluster resource exists\n")
	t.Logf("Cluster resource exists:\n%s", output)

	// Use clusterctl to describe the cluster
	PrintToTTY("\n📊 Fetching cluster status with clusterctl...\n")
	PrintToTTY("Running: %s describe cluster %s -n %s --show-conditions=all\n", clusterctlPath, provisionedClusterName, config.WorkloadClusterNamespace)
	PrintToTTY("This may take a few moments...\n")
	t.Logf("Monitoring cluster deployment status using clusterctl...")

	output, err = RunCommand(t, clusterctlPath, "describe", "cluster", provisionedClusterName, "-n", config.WorkloadClusterNamespace, "--show-conditions=all")
	if err != nil {
		PrintToTTY("\n⚠️  clusterctl describe failed (cluster may still be initializing)\n")
		PrintToTTY("Error: %v\n\n", err)
		t.Logf("clusterctl describe failed (cluster may still be initializing): %v\nOutput: %s", err, output)
	} else {
		PrintToTTY("\n✅ Successfully retrieved cluster status\n")
		PrintToTTY("\nCluster Status:\n%s\n\n", output)
		t.Logf("Cluster status:\n%s", output)
	}

	PrintToTTY("=== Cluster Monitoring Test Complete ===\n\n")
}

// TestDeployment_WaitForControlPlane waits for both control plane and machine pool to be ready.
// These two components deploy in parallel:
//   - AROControlPlane.Ready: HCP cluster + kubeconfig created
//   - AROMachinePool: worker node pool provisioned
//
// The test waits for BOTH to be ready before proceeding.
func TestDeployment_WaitForControlPlane(t *testing.T) {

	config := NewTestConfig()
	defer func() {
		reportHCPARMCheckFailure(t, RunHCPARMCheck(t, config))
	}()

	// Set KUBECONFIG for external cluster mode
	SetupKubeconfig(t, config)

	context := config.GetKubeContext()

	// Get the specific resource names for the cluster being deployed
	// This prevents checking the wrong resources when multiple clusters exist (issue #355)
	provisionedClusterName := config.GetProvisionedClusterName()
	controlPlaneName := config.GetProvisionedControlPlaneName()
	machinePoolName := config.GetProvisionedMachinePoolName()

	// Wait for both to be ready (with configurable timeout)
	timeout := config.ClusterDeploymentTimeout
	pollInterval := 30 * time.Second
	startTime := time.Now()

	// Get initial status to determine actual control plane kind for display
	initialData, initErr := MonitorCluster(t, context, config.WorkloadClusterNamespace, provisionedClusterName)
	controlPlaneKind := "ControlPlane" // fallback if we can't determine
	if initErr == nil {
		if initialData.ControlPlane.Kind != "" {
			controlPlaneKind = initialData.ControlPlane.Kind
		}
		if initialData.ControlPlane.Name != "" {
			controlPlaneName = initialData.ControlPlane.Name
		}
	}

	// Print to stderr for immediate visibility (unbuffered)
	PrintToTTY("\n=== Waiting for control plane and machine pool to be ready ===\n")
	PrintToTTY("Cluster: %s\n", provisionedClusterName)
	PrintToTTY("%s: %s\n", controlPlaneKind, controlPlaneName)
	PrintToTTY("MachinePool: %s\n", machinePoolName)
	PrintToTTY("Namespace: %s\n", config.WorkloadClusterNamespace)
	PrintToTTY("Timeout: %v | Poll interval: %v\n\n", timeout, pollInterval)
	t.Logf("Waiting for control plane and machine pool (namespace: %s, timeout: %v)...", config.WorkloadClusterNamespace, timeout)

	controlPlaneReady := false
	machinePoolReady := false

	stallTimeout := config.DeploymentStallTimeout
	stallEnabled := stallTimeout > 0
	lastProgressTime := startTime
	lastProgress := stallProgressState{}
	if stallEnabled {
		postInfraTimeout := stallTimeout * 2
		if stallTimeout >= timeout {
			PrintToTTY("Stall detection: enabled (infra: %v, post-infra: %v) — WARNING: stall timeout >= deployment timeout (%v), stall detection will never trigger\n\n",
				stallTimeout, postInfraTimeout, timeout)
		} else if postInfraTimeout >= timeout {
			PrintToTTY("Stall detection: enabled (infra: %v, post-infra: %v) — WARNING: post-infra stall timeout >= deployment timeout (%v), stall detection will not trigger during post-infrastructure phase\n\n",
				stallTimeout, postInfraTimeout, timeout)
		} else {
			PrintToTTY("Stall detection: enabled (infra: %v, post-infra: %v)\n\n", stallTimeout, postInfraTimeout)
		}
	}

	statusSnapshot := NewStatusSnapshot()
	iteration := 0
	for {
		elapsed := time.Since(startTime)
		remaining := timeout - elapsed

		if elapsed > timeout {
			PrintToTTY("\n❌ Timeout reached after %v\n\n", elapsed.Round(time.Second))

			// Dump diagnostics for not-ready infrastructure resources
			CollectAndDumpInfraDiagnostics(t, context, config.WorkloadClusterNamespace, provisionedClusterName)

			t.Errorf("Timeout waiting for deployment after %v.\n"+
				"  ControlPlane ready: %v\n"+
				"  MachinePool ready: %v\n\n"+
				"Troubleshooting steps:\n"+
				"  1. Check ControlPlane status: kubectl --context %s -n %s get %s %s -o yaml\n"+
				"  2. Check MachinePool status: kubectl --context %s -n %s get machinepool %s -o yaml\n"+
				"  3. Check cluster conditions: kubectl --context %s -n %s get clusters.cluster.x-k8s.io %s -o yaml\n"+
				"  4. Check controller logs: kubectl --context %s -n capz-system logs -l control-plane=controller-manager --tail=100\n\n"+
				"To increase timeout: export DEPLOYMENT_TIMEOUT=120m",
				elapsed.Round(time.Second),
				controlPlaneReady, machinePoolReady,
				context, config.WorkloadClusterNamespace, strings.ToLower(controlPlaneKind), controlPlaneName,
				context, config.WorkloadClusterNamespace, machinePoolName,
				context, config.WorkloadClusterNamespace, provisionedClusterName,
				context)
			return
		}

		iteration++

		// Use MonitorCluster to get status dynamically
		data, err := MonitorCluster(t, context, config.WorkloadClusterNamespace, provisionedClusterName)
		if err != nil {
			PrintToTTY("[%d] ⚠️  monitor-cluster-json.sh failed: %v\n", iteration, err)
			// lastProgress used as currentProgress: no fresh data, so preserve the phase from the last successful check.
			checkStallTimeout(t, stallEnabled, stallTimeout, lastProgressTime, lastProgress, lastProgress, context, config.WorkloadClusterNamespace, provisionedClusterName)
			time.Sleep(pollInterval)
			continue
		}

		if data.ControlPlane.Kind != "" {
			controlPlaneKind = data.ControlPlane.Kind
		}
		if data.ControlPlane.Name != "" {
			controlPlaneName = data.ControlPlane.Name
		}

		// Fail-fast: check Cluster.Phase for terminal failure
		if data.Cluster.Phase == ClusterPhaseFailed {
			PrintToTTY("\n❌ Cluster phase is Failed — aborting early\n\n")
			t.Fatalf("Cluster phase is 'Failed' — deployment cannot recover.\n\n"+
				"Check cluster status:\n"+
				"  kubectl --context %s -n %s get clusters.cluster.x-k8s.io %s -o yaml",
				context, config.WorkloadClusterNamespace, provisionedClusterName)
		}

		// Fail-fast: check ControlPlane conditions for permanent failures
		if err := CheckK8sConditionsForPermanentFailure(data.ControlPlane.Conditions); err != nil {
			PrintToTTY("\n❌ Permanent failure detected in %s conditions — aborting early\n", controlPlaneKind)
			PrintToTTY("   %v\n\n", err)
			t.Fatalf("Permanent failure in %s conditions — deployment cannot recover.\n%v\n\n"+
				"Check control plane status:\n"+
				"  kubectl --context %s -n %s get %s %s -o yaml",
				controlPlaneKind, err,
				context, config.WorkloadClusterNamespace, strings.ToLower(controlPlaneKind), controlPlaneName)
		}

		// Fail-fast: check MachinePool infrastructure conditions for permanent failures
		for _, mp := range data.MachinePools {
			if mp.Infrastructure != nil {
				if err := CheckK8sConditionsForPermanentFailure(mp.Infrastructure.Conditions); err != nil {
					PrintToTTY("\n❌ Permanent failure detected in %s conditions — aborting early\n", mp.Infrastructure.Kind)
					PrintToTTY("   %v\n\n", err)
					infraName := mp.Infrastructure.Name
					if infraName == "" {
						infraName = mp.Name
					}
					t.Fatalf("Permanent failure in %s conditions — deployment cannot recover.\n%v\n\n"+
						"Check machine pool status:\n"+
						"  kubectl --context %s -n %s get %s %s -o yaml",
						mp.Infrastructure.Kind, err,
						context, config.WorkloadClusterNamespace, strings.ToLower(mp.Infrastructure.Kind), infraName)
				}
			}
		}

		var statusBlock strings.Builder
		statusBlock.WriteString("[#] Checking deployment status...\n")

		// Check ControlPlane ready status (works for ARO/ROSA dynamically)
		if !controlPlaneReady {
			cpKind := controlPlaneKind
			cpState := data.ControlPlane.State

			if data.ControlPlane.Ready {
				controlPlaneReady = true
				fmt.Fprintf(&statusBlock, "[#] ✅ %s.Ready: true (took %v)\n", cpKind, elapsed.Round(time.Second))
				t.Logf("%s.Ready=true (took %v)", cpKind, elapsed.Round(time.Second))
			} else {
				if cpState != nil && *cpState != "" {
					fmt.Fprintf(&statusBlock, "[#] ⏳ %s.Ready: false (state: %s)\n", cpKind, *cpState)
				} else {
					fmt.Fprintf(&statusBlock, "[#] ⏳ %s.Ready: false\n", cpKind)
				}
			}
		} else {
			fmt.Fprintf(&statusBlock, "[#] ✅ %s.Ready: true\n", controlPlaneKind)
		}

		// Check MachinePool status (only for providers that use them, like ARO)
		if !machinePoolReady {
			if len(data.MachinePools) == 0 {
				// No MachinePools (e.g., ROSA with embedded machine pool config)
				machinePoolReady = true
				fmt.Fprintf(&statusBlock, "[#] ✅ MachinePool: not applicable (embedded in control plane)\n")
			} else {
				// ARO has MachinePools - display first one's status
				mp := data.MachinePools[0]

				// Check if MachinePool phase exists (derive from conditions or replicas)
				var phase string
				ready := false
				if mp.ReadyReplicas > 0 && mp.ReadyReplicas >= mp.Replicas {
					phase = "Running"
					ready = true
				} else if mp.Replicas > 0 {
					phase = "Provisioning"
				}

				if ready {
					machinePoolReady = true
					fmt.Fprintf(&statusBlock, "[#] ✅ MachinePool: %s (replicas: %d/%d, took %v)\n", phase, mp.ReadyReplicas, mp.Replicas, elapsed.Round(time.Second))
					t.Logf("MachinePool %s replicas=%d/%d (took %v)", phase, mp.ReadyReplicas, mp.Replicas, elapsed.Round(time.Second))
				} else if phase != "" {
					fmt.Fprintf(&statusBlock, "[#] ⏳ MachinePool: %s (replicas: %d/%d)\n", phase, mp.ReadyReplicas, mp.Replicas)
				} else {
					fmt.Fprintf(&statusBlock, "[#] ⏳ MachinePool: not found yet\n")
				}

				// Display provider-specific MachinePool status (e.g., AROMachinePool, ROSAMachinePool)
				if mp.Infrastructure != nil {
					infraKind := mp.Infrastructure.Kind
					infraReady := mp.Infrastructure.Ready
					infraProvState := mp.Infrastructure.ProvisioningState

					// Build status line with only non-empty fields
					statusParts := []string{fmt.Sprintf("ready=%v", infraReady)}
					if infraProvState != "" {
						statusParts = append(statusParts, fmt.Sprintf("provisioningState=%s", infraProvState))
					}
					statusLine := strings.Join(statusParts, " ")

					if infraReady {
						fmt.Fprintf(&statusBlock, "[#] ✅ %s: %s\n", infraKind, statusLine)
					} else {
						fmt.Fprintf(&statusBlock, "[#] ⏳ %s: %s\n", infraKind, statusLine)
					}

					// Display infrastructure machine pool conditions for better visibility (AROMachinePool, ROSAMachinePool, etc.)
					if len(mp.Infrastructure.Conditions) > 0 {
						// Show all conditions when not ready, only non-True when ready
						if !ready {
							fmt.Fprintf(&statusBlock, "[#] 📋 %s conditions:\n", infraKind)
							statusBlock.WriteString(FormatK8sConditions(mp.Infrastructure.Conditions))
						} else {
							nonTrueConditions := FormatNonTrueK8sConditions(mp.Infrastructure.Conditions)
							if strings.TrimSpace(nonTrueConditions) != "" {
								fmt.Fprintf(&statusBlock, "[#] ⚠️  %s conditions (not True):\n", infraKind)
								statusBlock.WriteString(nonTrueConditions)
							}
						}
					}
				}
			}
		} else {
			if len(data.MachinePools) > 0 {
				fmt.Fprintf(&statusBlock, "[#] ✅ MachinePool: ready\n")
			}
		}

		// Print the per-poll status lines only when they changed since the last poll;
		// the progress heartbeat (ReportProgress) still prints every cycle.
		if blk := statusBlock.String(); statusSnapshot.Changed("poll-status", blk) {
			PrintToTTY("%s", strings.ReplaceAll(blk, "[#]", fmt.Sprintf("[%d]", iteration)))
		}

		if stallEnabled {
			currentCPState := ""
			if data.ControlPlane.State != nil {
				currentCPState = *data.ControlPlane.State
			}
			currentMPReplicas := 0
			currentMPState := ""
			if len(data.MachinePools) > 0 {
				currentMPReplicas = data.MachinePools[0].ReadyReplicas
				if data.MachinePools[0].Infrastructure != nil {
					currentMPState = data.MachinePools[0].Infrastructure.ProvisioningState
				}
			}
			infraReady := 0
			infraTotal := 0
			infraStatus := GetInfrastructureResourceStatusFromK8sConditions(data.Infrastructure.Resources, data.Infrastructure.Conditions)
			if infraStatus.TotalResources > 0 {
				infraTotal = infraStatus.TotalResources
				infraReady = infraStatus.ReadyResources
			}

			current := stallProgressState{
				cpReady:             controlPlaneReady,
				cpState:             currentCPState,
				mpReadyReplicas:     currentMPReplicas,
				mpProvisioningState: currentMPState,
				infraTotalResources: infraTotal,
				infraResourceReady:  infraReady,
				infraComplete:       infraTotal > 0 && infraReady == infraTotal,
			}

			if current != lastProgress {
				lastProgressTime = time.Now()
				lastProgress = current
			}

			checkStallTimeout(t, stallEnabled, stallTimeout, lastProgressTime, lastProgress, current, context, config.WorkloadClusterNamespace, provisionedClusterName)
		}

		// Both ready — done
		if controlPlaneReady && machinePoolReady {
			cpKind := controlPlaneKind
			if len(data.MachinePools) > 0 {
				PrintToTTY("\n✅ Control plane and machine pool are ready! (took %v)\n\n", elapsed.Round(time.Second))
				t.Logf("Both %s and MachinePool ready (took %v)", cpKind, elapsed.Round(time.Second))
			} else {
				PrintToTTY("\n✅ Control plane is ready! (took %v)\n\n", elapsed.Round(time.Second))
				t.Logf("%s ready (took %v)", cpKind, elapsed.Round(time.Second))
			}

			// Display final ControlPlane conditions that are not "True"
			if len(data.ControlPlane.Conditions) > 0 {
				nonTrueConditions := FormatNonTrueK8sConditions(data.ControlPlane.Conditions)
				if strings.TrimSpace(nonTrueConditions) != "" {
					PrintToTTY("⚠️  Final %s conditions (not True):\n", cpKind)
					PrintToTTY("%s", nonTrueConditions)
				}
			}

			// Display final infrastructure status
			finalInfra := GetInfrastructureResourceStatusFromK8sConditions(data.Infrastructure.Resources, data.Infrastructure.Conditions)
			if finalInfra.TotalResources > 0 {
				ReportInfrastructureProgress(t, iteration, elapsed, time.Duration(0), finalInfra)
			}

			return
		}

		// Display control plane conditions
		if len(data.ControlPlane.Conditions) > 0 {
			if !controlPlaneReady {
				// Not ready yet: show all conditions (only when changed since last poll)
				conditions := FormatK8sConditions(data.ControlPlane.Conditions)
				if statusSnapshot.Changed("controlplane-conditions", conditions) {
					PrintToTTY("[%d] 📋 %s conditions:\n", iteration, controlPlaneKind)
					PrintToTTY("%s", conditions)
				}
			} else {
				// Ready: show only non-True conditions to highlight any lingering issues
				nonTrueConditions := FormatNonTrueK8sConditions(data.ControlPlane.Conditions)
				if strings.TrimSpace(nonTrueConditions) != "" && statusSnapshot.Changed("controlplane-nontrue-conditions", nonTrueConditions) {
					PrintToTTY("[%d] ⚠️  %s conditions (not True):\n", iteration, controlPlaneKind)
					PrintToTTY("%s", nonTrueConditions)
				}
			}
		}

		// Display infrastructure resource progress
		infraStatus := GetInfrastructureResourceStatusFromK8sConditions(data.Infrastructure.Resources, data.Infrastructure.Conditions)
		if infraStatus.TotalResources > 0 && statusSnapshot.Changed("infrastructure", FormatInfrastructureProgress(infraStatus)) {
			ReportInfrastructureProgress(t, iteration, elapsed, remaining, infraStatus)
		}

		// Report progress using helper function
		ReportProgress(t, iteration, elapsed, remaining, timeout)

		time.Sleep(pollInterval)
	}
}

// TestDeployment_VerifyHCPDiagnosticSetting exercises customer-managed control-plane logging through ASO.
func TestDeployment_VerifyHCPDiagnosticSetting(t *testing.T) {
	config := diagnosticSettingConfig(t)
	if !diagnosticSettingServed(t, config) {
		t.Fatalf("%s is required for HCP logging; install the DiagnosticSetting CRD on the management cluster", diagnosticAPIVersion)
	}
	owner, resourceID := diagnosticHCP(t, config)
	if resourceID == "" {
		t.Fatalf("HcpOpenShiftCluster %q has no ARM resource ID in namespace %s", owner, config.WorkloadClusterNamespace)
	}
	categories := diagnosticAzure(t, "categories", "list", "--resource", resourceID,
		"--query", "(value || @)[?categoryType=='Logs'].name", "-o", "tsv")
	if missing := missingDiagnosticCategories(strings.Fields(categories)); len(missing) > 0 {
		t.Fatalf("HCP %s does not advertise these log categories: %s", resourceID, strings.Join(missing, ", "))
	}

	if err := resolveHCPSubscriptionID(t, config); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(strings.ToLower(resourceID), "/subscriptions/"+strings.ToLower(config.AzureSubscriptionID)+"/") {
		t.Fatalf("HCP %s is outside the diagnostic destinations' subscription %s", resourceID, config.AzureSubscriptionID)
	}
	location := diagnosticKubectl(t, config, "get", "hcpopenshiftclusters.redhatopenshift.azure.com", owner, "-o", "jsonpath={.spec.location}")
	if location == "" {
		t.Fatalf("HcpOpenShiftCluster %s has no location for diagnostic destinations", owner)
	}
	// Phase 07 might never run if provisioning or ASO reconciliation fails.
	t.Cleanup(func() {
		if t.Failed() {
			cleanupHCPDiagnostics(t, config)
		}
	})
	storageID := createDiagnosticStorage(t, config, location)
	ruleID := createDiagnosticEventHub(t, config, location)
	applyDiagnosticSetting(t, config, owner, storageID, ruleID)
	waitForDiagnosticSetting(t, config)
	output := diagnosticAzure(t, "show", "--name", diagnosticAzureName, "--resource", resourceID, "-o", "json")
	if err := verifyDiagnosticDestination(output, storageID, ruleID); err != nil {
		t.Fatal(err)
	}
}

var diagnosticLogCategories = []string{
	"kube-apiserver",
	"kube-audit",
	"kube-audit-admin",
	"kube-controller-manager",
	"kube-scheduler",
	"cloud-controller-manager",
	"csi-azuredisk-controller",
	"csi-azurefile-controller",
	"csi-snapshot-controller",
}

func missingDiagnosticCategories(actual []string) []string {
	var missing []string
	for _, category := range diagnosticLogCategories {
		if !slices.Contains(actual, category) {
			missing = append(missing, category)
		}
	}
	return missing
}

func diagnosticSettingServed(t *testing.T, config *TestConfig) bool {
	t.Helper()
	return diagnosticKubectl(t, config, "get", "crd", diagnosticResource, "--ignore-not-found", "-o",
		"jsonpath={.spec.versions[?(@.name==\""+diagnosticVersion+"\")].served}") == "true"
}

func diagnosticTags(config *TestConfig) []string {
	tags := make(map[string]string)
	maps.Copy(tags, config.ResourceTags)
	tags["capi-test-run-id"] = config.ClusterNamePrefix
	tags[diagnosticNamespaceTag] = config.WorkloadClusterNamespace
	return sortedTagPairs(tags, "=")
}

func createDiagnosticStorage(t *testing.T, config *TestConfig, location string) string {
	t.Helper()
	name := diagnosticAccountName(config)
	account := findDiagnosticResource(t, config, "storage", "account", name)
	if account != nil && account.ProvisioningState == "Succeeded" {
		return account.ID
	}
	args := []string{"storage", "account", "create", "--subscription", config.AzureSubscriptionID,
		"--resource-group", config.ResourceGroupName, "--name", name, "--location", location,
		"--kind", "StorageV2", "--sku", "Standard_LRS", "--allow-blob-public-access", "false",
		"--query", "id", "-o", "tsv", "--only-show-errors", "--tags"}
	args = append(args, diagnosticTags(config)...)
	id, err := RunCommand(t, "az", args...)
	if err != nil || id == "" {
		t.Fatalf("creating diagnostic storage account %s: %v: %s", name, err, id)
	}
	return id
}

func createDiagnosticEventHub(t *testing.T, config *TestConfig, location string) string {
	t.Helper()
	name := diagnosticEventHubNamespace(config)
	namespace := findDiagnosticResource(t, config, "eventhubs", "namespace", name)
	if namespace == nil || namespace.ProvisioningState != "Succeeded" {
		args := []string{"eventhubs", "namespace", "create", "--subscription", config.AzureSubscriptionID,
			"--resource-group", config.ResourceGroupName, "--name", name, "--location", location,
			"--sku", "Standard", "--only-show-errors", "-o", "none", "--tags"}
		if output, err := RunCommand(t, "az", append(args, diagnosticTags(config)...)...); err != nil {
			t.Fatalf("creating diagnostic Event Hubs namespace %s: %v: %s", name, err, output)
		}
	}

	// Both child operations are ARM create-or-update requests, including after a partial deployment.
	scope := []string{"--subscription", config.AzureSubscriptionID, "--resource-group", config.ResourceGroupName,
		"--namespace-name", name, "--only-show-errors"}
	hub := []string{"eventhubs", "eventhub", "create", "--name", diagnosticHubName, "-o", "none"}
	if output, err := RunCommand(t, "az", append(hub, scope...)...); err != nil {
		t.Fatalf("creating diagnostic event hub in %s: %v: %s", name, err, output)
	}
	rule := []string{"eventhubs", "namespace", "authorization-rule", "create", "--name", "azure-monitor",
		"--rights", "Manage", "Send", "Listen", "--query", "id", "-o", "tsv"}
	id, err := RunCommand(t, "az", append(rule, scope...)...)
	if err != nil || id == "" {
		t.Fatalf("creating diagnostic namespace authorization rule in %s: %v: %s", name, err, id)
	}
	return id
}

func applyDiagnosticSetting(t *testing.T, config *TestConfig, owner, storageID, ruleID string) {
	t.Helper()
	var manifest strings.Builder
	fmt.Fprintf(&manifest, `apiVersion: %s
kind: DiagnosticSetting
metadata:
  name: %q
  namespace: %q
spec:
  azureName: %q
  owner:
    group: redhatopenshift.azure.com
    kind: HcpOpenShiftCluster
    name: %q
  storageAccountReference:
    armId: %q
  eventHubName: %q
  eventHubAuthorizationRuleReference:
    armId: %q
  logs:
`, diagnosticAPIVersion, diagnosticSettingName(config), config.WorkloadClusterNamespace,
		diagnosticAzureName, owner, storageID, diagnosticHubName, ruleID)
	for _, category := range diagnosticLogCategories {
		fmt.Fprintf(&manifest, "    - category: %q\n      enabled: true\n", category)
	}
	path := filepath.Join(t.TempDir(), "diagnostic-setting.yaml")
	if err := os.WriteFile(path, []byte(manifest.String()), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ApplyWithRetryInNamespace(t, config.GetKubeContext(), config.WorkloadClusterNamespace, path, DefaultApplyMaxRetries); err != nil {
		t.Fatalf("applying ASO DiagnosticSetting: %v", err)
	}
}

func waitForDiagnosticSetting(t *testing.T, config *TestConfig) {
	t.Helper()
	deadline := time.Now().Add(config.ASOControllerTimeout)
	for {
		output := diagnosticKubectl(t, config, "get", diagnosticResource, diagnosticSettingName(config), "--request-timeout=30s", "-o", "json")
		ready, detail, err := diagnosticReadiness(output)
		if err != nil {
			t.Fatal(err)
		}
		if ready {
			return
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("timed out waiting for ASO DiagnosticSetting: %s", detail)
		}
		time.Sleep(min(10*time.Second, remaining))
	}
}

func diagnosticReadiness(output string) (bool, string, error) {
	var setting struct {
		Metadata struct{ Generation int64 }
		Status   struct {
			Conditions []struct {
				K8sCondition
				ObservedGeneration int64
				Severity           string
			}
		}
	}
	if err := json.Unmarshal([]byte(output), &setting); err != nil {
		return false, "", fmt.Errorf("decoding ASO DiagnosticSetting: %w", err)
	}
	for _, c := range setting.Status.Conditions {
		if c.Type != "Ready" {
			continue
		}
		detail := fmt.Sprintf("Ready=%s at generation %d/%d: %s %s", c.Status, c.ObservedGeneration, setting.Metadata.Generation, c.Reason, c.Message)
		current := setting.Metadata.Generation > 0 && c.ObservedGeneration == setting.Metadata.Generation
		if current && c.Status == "False" && c.Severity == "Error" {
			return false, detail, fmt.Errorf("ASO DiagnosticSetting reconciliation failed: %s", detail)
		}
		return current && c.Status == "True", detail, nil
	}
	return false, "ASO has not reported a Ready condition", nil
}

func verifyDiagnosticDestination(output, storageID, ruleID string) error {
	var setting struct {
		EventHubName                string
		EventHubAuthorizationRuleID string
		StorageAccountID            string
		Logs                        []struct {
			Category string
			Enabled  bool
		}
	}
	if err := json.Unmarshal([]byte(output), &setting); err != nil {
		return fmt.Errorf("decoding Azure diagnostic setting: %w", err)
	}
	if !strings.EqualFold(setting.StorageAccountID, storageID) {
		return fmt.Errorf("Azure diagnostic setting storage account %q, expected %q", setting.StorageAccountID, storageID)
	}
	if setting.EventHubName != diagnosticHubName {
		return fmt.Errorf("Azure diagnostic setting event hub %q, expected %q", setting.EventHubName, diagnosticHubName)
	}
	if !strings.EqualFold(setting.EventHubAuthorizationRuleID, ruleID) {
		return fmt.Errorf("Azure diagnostic setting authorization rule %q, expected %q", setting.EventHubAuthorizationRuleID, ruleID)
	}
	var enabled []string
	for _, log := range setting.Logs {
		if log.Enabled {
			enabled = append(enabled, log.Category)
		}
	}
	if missing := missingDiagnosticCategories(enabled); len(missing) > 0 {
		return fmt.Errorf("missing enabled diagnostic log categories: %s", strings.Join(missing, ", "))
	}
	return nil
}

// TestDeployment_WaitForExternalAuthReady waits for the ExternalAuthReady condition on the control plane
// to become True. ExternalAuth requires at least one ready machine pool, so this test must run after
// TestDeployment_WaitForControlPlane (which waits for both ControlPlane.Ready and MachinePool.Ready).
//
// This is ARO-specific: the AROControlPlane has an ExternalAuthReady condition that tracks whether
// the external authentication configuration (e.g., Azure AD integration) has been reconciled.
// ROSA handles authentication differently and does not use this condition.
//
// The ExternalAuthReady condition often shows as "ReconciliationFailed" with message
// "requires at least one ready machine pool" while machine pools are still provisioning.
// Once machine pools are ready, the controller reconciles ExternalAuth and the condition becomes True.
func TestDeployment_WaitForExternalAuthReady(t *testing.T) {
	config := NewTestConfig()

	// ExternalAuthReady is ARO-specific
	if !config.HasProvider("aro") {
		t.Skip("Skipping ARO-specific test (ExternalAuthReady condition is ARO-specific)")
	}

	SetupKubeconfig(t, config)

	context := config.GetKubeContext()
	provisionedClusterName := config.GetProvisionedClusterName()

	RequireClusterResource(t, context, config.WorkloadClusterNamespace, provisionedClusterName)

	timeout := 10 * time.Minute
	pollInterval := 15 * time.Second
	startTime := time.Now()

	PrintToTTY("\n=== Waiting for ExternalAuthReady ===\n")
	PrintToTTY("Cluster: %s | Namespace: %s\n", provisionedClusterName, config.WorkloadClusterNamespace)
	PrintToTTY("Timeout: %v | Poll interval: %v\n\n", timeout, pollInterval)
	t.Logf("Waiting for ExternalAuthReady (namespace: %s, timeout: %v)...", config.WorkloadClusterNamespace, timeout)

	for {
		elapsed := time.Since(startTime)
		if elapsed > timeout {
			PrintToTTY("\n❌ Timeout reached after %v waiting for ExternalAuthReady\n\n", elapsed.Round(time.Second))
			t.Fatalf("Timeout waiting for ExternalAuthReady after %v.\n\n"+
				"Check control plane conditions:\n"+
				"  kubectl --context %s -n %s get arocontrolplane -o yaml",
				elapsed.Round(time.Second), context, config.WorkloadClusterNamespace)
		}

		data, err := MonitorCluster(t, context, config.WorkloadClusterNamespace, provisionedClusterName)
		if err != nil {
			PrintToTTY("⏳ Waiting for cluster data... (%v)\n", elapsed.Round(time.Second))
			time.Sleep(pollInterval)
			continue
		}

		// Fail-fast: check all control plane conditions for permanent failures
		if err := CheckK8sConditionsForPermanentFailure(data.ControlPlane.Conditions); err != nil {
			PrintToTTY("\n❌ Permanent failure detected in %s conditions — aborting early\n", data.ControlPlane.Kind)
			PrintToTTY("   %v\n\n", err)
			t.Fatalf("Permanent failure in %s conditions — deployment cannot recover.\n%v\n\n"+
				"Check control plane status:\n"+
				"  kubectl --context %s -n %s get %s -o yaml",
				data.ControlPlane.Kind, err,
				context, config.WorkloadClusterNamespace, strings.ToLower(data.ControlPlane.Kind))
		}

		// Search for ExternalAuthReady in control plane conditions
		found := false
		for _, cond := range data.ControlPlane.Conditions {
			if cond.Type == "ExternalAuthReady" {
				found = true
				if cond.Status == "True" {
					PrintToTTY("✅ ExternalAuthReady is True (took %v)\n\n", elapsed.Round(time.Second))
					t.Logf("ExternalAuthReady=True (took %v)", elapsed.Round(time.Second))
					return
				}
				// Show status with reason/message for visibility
				detail := cond.Status
				if cond.Reason != "" {
					detail = fmt.Sprintf("%s (%s)", cond.Status, cond.Reason)
				}
				if cond.Message != "" {
					detail = fmt.Sprintf("%s - %s", detail, cond.Message)
				}
				PrintToTTY("⏳ ExternalAuthReady: %s (elapsed %v)\n", detail, elapsed.Round(time.Second))
			}
		}

		if !found {
			PrintToTTY("⏳ ExternalAuthReady condition not found yet (elapsed %v)\n", elapsed.Round(time.Second))
		}

		time.Sleep(pollInterval)
	}
}

// TestDeployment_VerifyInfrastructureResources waits for AROCluster infrastructure to be fully ready.
// This test polls AROCluster.status.conditions[] for NetworkInfrastructureReady=True,
// which is the controller's authoritative signal that all infrastructure resources are
// properly reconciled and the deployment can proceed to HCP creation.
//
// Checking resource counts alone (46/46) is insufficient: all resources can report ready=true
// while NetworkInfrastructureReady is still False.
//
// NOTE: This is ARO-specific. ROSA uses a managed service model where infrastructure
// is handled automatically - once ROSAControlPlane is ready, deployment can proceed.
func TestDeployment_VerifyInfrastructureResources(t *testing.T) {
	config := NewTestConfig()

	// Skip for non-ARO providers (NetworkInfrastructureReady and .status.resources[] are ARO-specific)
	if !config.HasProvider("aro") {
		t.Skip("Skipping ARO-specific test (NetworkInfrastructureReady condition and infrastructure resource tracking is ARO-specific)")
	}

	// Set KUBECONFIG for external cluster mode
	SetupKubeconfig(t, config)

	context := config.GetKubeContext()
	provisionedClusterName := config.GetProvisionedClusterName()

	RequireClusterResource(t, context, config.WorkloadClusterNamespace, provisionedClusterName)

	timeout := config.ClusterDeploymentTimeout
	pollInterval := 30 * time.Second
	startTime := time.Now()

	PrintToTTY("\n=== Waiting for NetworkInfrastructureReady ===\n")
	PrintToTTY("Cluster: %s | Namespace: %s\n", provisionedClusterName, config.WorkloadClusterNamespace)
	PrintToTTY("Timeout: %v | Poll interval: %v\n\n", timeout, pollInterval)
	t.Logf("Waiting for NetworkInfrastructureReady (namespace: %s, timeout: %v)...", config.WorkloadClusterNamespace, timeout)

	statusSnapshot := NewStatusSnapshot()
	iteration := 0
	for {
		elapsed := time.Since(startTime)
		remaining := timeout - elapsed

		if elapsed > timeout {
			PrintToTTY("\n❌ Timeout reached after %v waiting for NetworkInfrastructureReady\n\n", elapsed.Round(time.Second))

			// Dump diagnostics for not-ready infrastructure resources
			CollectAndDumpInfraDiagnostics(t, context, config.WorkloadClusterNamespace, provisionedClusterName)

			t.Fatalf("Timeout waiting for NetworkInfrastructureReady after %v.\n\n"+
				"Check AROCluster status:\n"+
				"  kubectl --context %s -n %s get arocluster %s -o yaml",
				elapsed.Round(time.Second), context, config.WorkloadClusterNamespace, provisionedClusterName)
		}

		iteration++

		// Use MonitorCluster to get status
		data, err := MonitorCluster(t, context, config.WorkloadClusterNamespace, provisionedClusterName)
		if err != nil {
			PrintToTTY("[%d] ⚠️  monitor-cluster-json.sh failed: %v\n", iteration, err)
			time.Sleep(pollInterval)
			continue
		}

		// Fail-fast: check infrastructure conditions for permanent failures
		if err := CheckK8sConditionsForPermanentFailure(data.Infrastructure.Conditions); err != nil {
			PrintToTTY("\n❌ Permanent failure detected in %s conditions — aborting early\n", data.Infrastructure.Kind)
			PrintToTTY("   %v\n\n", err)
			infraName := data.Infrastructure.Name
			if infraName == "" {
				infraName = provisionedClusterName
			}
			t.Fatalf("Permanent failure in %s conditions — deployment cannot recover.\n%v\n\n"+
				"Check infrastructure status:\n"+
				"  kubectl --context %s -n %s get %s %s -o yaml",
				data.Infrastructure.Kind, err,
				context, config.WorkloadClusterNamespace, strings.ToLower(data.Infrastructure.Kind), infraName)
		}

		// Get infrastructure status from already-parsed data
		infraStatus := GetInfrastructureResourceStatusFromK8sConditions(data.Infrastructure.Resources, data.Infrastructure.Conditions)

		if infraStatus.TotalResources == 0 {
			PrintToTTY("[%d] ⚠️  No infrastructure resources found yet\n", iteration)
			ReportProgress(t, iteration, elapsed, remaining, timeout)
			time.Sleep(pollInterval)
			continue
		}

		// Display infrastructure progress (detailed block only when changed)
		if statusSnapshot.Changed("infrastructure", FormatInfrastructureProgress(infraStatus)) {
			ReportInfrastructureProgress(t, iteration, elapsed, remaining, infraStatus)
		}

		// Check NetworkInfrastructureReady condition
		for _, cond := range infraStatus.Conditions {
			if cond.Type == "NetworkInfrastructureReady" {
				if cond.Status == "True" {
					PrintToTTY("\n✅ NetworkInfrastructureReady is True (took %v)\n", elapsed.Round(time.Second))
					PrintToTTY("✅ %d/%d infrastructure resources reconciled\n\n",
						infraStatus.ReadyResources, infraStatus.TotalResources)
					t.Logf("NetworkInfrastructureReady=True, %d resources reconciled (took %v)",
						infraStatus.TotalResources, elapsed.Round(time.Second))
					return
				}
				detail := cond.Status
				if cond.Reason != "" {
					detail = fmt.Sprintf("%s (%s)", cond.Status, cond.Reason)
				}
				PrintToTTY("[%d] ⏳ NetworkInfrastructureReady: %s\n", iteration, detail)
			}
		}

		ReportProgress(t, iteration, elapsed, remaining, timeout)
		time.Sleep(pollInterval)
	}
}

// TestDeployment_VerifyAROClusterReady verifies AROCluster.status.ready becomes True.
// This follows AROControlPlane.Ready (step 8) in the deployment sequence.
func TestDeployment_VerifyAROClusterReady(t *testing.T) {
	config := NewTestConfig()

	// Skip for non-ARO providers (AROCluster.Ready is ARO-specific)
	if !config.HasProvider("aro") {
		t.Skip("Skipping ARO-specific test (AROCluster resource is not used by this provider)")
	}

	SetupKubeconfig(t, config)

	context := config.GetKubeContext()
	provisionedClusterName := config.GetProvisionedClusterName()

	RequireClusterResource(t, context, config.WorkloadClusterNamespace, provisionedClusterName)

	timeout := 5 * time.Minute
	pollInterval := 10 * time.Second
	startTime := time.Now()

	// Get initial status to determine infrastructure kind
	initialData, err := MonitorCluster(t, context, config.WorkloadClusterNamespace, provisionedClusterName)
	infraKind := "Infrastructure" // fallback
	if err == nil && initialData.Infrastructure.Kind != "" {
		infraKind = initialData.Infrastructure.Kind
	}
	infraResourceType := strings.ToLower(infraKind) + "s"

	PrintToTTY("\n=== Waiting for %s.Ready ===\n", infraKind)
	PrintToTTY("Cluster: %s | Namespace: %s\n", provisionedClusterName, config.WorkloadClusterNamespace)
	PrintToTTY("Command: kubectl --context %s -n %s get %s %s -o jsonpath={.status.ready}\n\n",
		context, config.WorkloadClusterNamespace, infraResourceType, provisionedClusterName)

	for {
		elapsed := time.Since(startTime)
		if elapsed > timeout {
			// Dump diagnostics for not-ready infrastructure resources
			CollectAndDumpInfraDiagnostics(t, context, config.WorkloadClusterNamespace, provisionedClusterName)

			t.Fatalf("Timeout after %v waiting for %s.Ready=true.\n"+
				"  kubectl --context %s -n %s get %s %s -o yaml",
				elapsed.Round(time.Second), infraKind, context, config.WorkloadClusterNamespace, infraResourceType, provisionedClusterName)
		}

		// Use monitoring script to get infrastructure status
		data, err := MonitorCluster(t, context, config.WorkloadClusterNamespace, provisionedClusterName)
		var ready bool
		var status string
		if err == nil && data.Infrastructure.Ready {
			ready = true
			status = "true"
		} else if err == nil {
			status = "false"
		} else {
			status = "<not set yet>"
		}

		if ready {
			PrintToTTY("✅ %s.Ready is True (took %v)\n\n", data.Infrastructure.Kind, elapsed.Round(time.Second))
			t.Logf("%s.Ready=true (took %v)", data.Infrastructure.Kind, elapsed.Round(time.Second))
			return
		}

		// Fail-fast: check infrastructure conditions for permanent failures
		if err == nil {
			if failErr := CheckK8sConditionsForPermanentFailure(data.Infrastructure.Conditions); failErr != nil {
				PrintToTTY("\n❌ Permanent failure detected in %s conditions — aborting early\n", data.Infrastructure.Kind)
				PrintToTTY("   %v\n\n", failErr)
				t.Fatalf("Permanent failure in %s conditions — deployment cannot recover.\n%v\n\n"+
					"Check infrastructure status:\n"+
					"  kubectl --context %s -n %s get %s %s -o yaml",
					data.Infrastructure.Kind, failErr,
					context, config.WorkloadClusterNamespace, infraResourceType, provisionedClusterName)
			}
		}

		displayKind := infraKind
		if data != nil && data.Infrastructure.Kind != "" {
			displayKind = data.Infrastructure.Kind
		}
		PrintToTTY("⏳ %s.Ready: %s (elapsed %v)\n", displayKind, status, elapsed.Round(time.Second))
		time.Sleep(pollInterval)
	}
}

// TestDeployment_VerifyClusterProvisioned verifies cluster.status.initialization.infrastructureProvisioned becomes True.
// This follows AROCluster.Ready (step 9) in the deployment sequence.
func TestDeployment_VerifyClusterProvisioned(t *testing.T) {
	config := NewTestConfig()

	SetupKubeconfig(t, config)

	context := config.GetKubeContext()
	provisionedClusterName := config.GetProvisionedClusterName()

	RequireClusterResource(t, context, config.WorkloadClusterNamespace, provisionedClusterName)

	timeout := 5 * time.Minute
	pollInterval := 10 * time.Second
	startTime := time.Now()

	PrintToTTY("\n=== Waiting for Cluster.Initialization.InfrastructureProvisioned ===\n")
	PrintToTTY("Cluster: %s | Namespace: %s\n", provisionedClusterName, config.WorkloadClusterNamespace)
	PrintToTTY("Command: kubectl --context %s -n %s get clusters.cluster.x-k8s.io %s -o jsonpath={.status.initialization.infrastructureProvisioned}\n\n",
		context, config.WorkloadClusterNamespace, provisionedClusterName)

	for {
		elapsed := time.Since(startTime)
		if elapsed > timeout {
			// Dump diagnostics for not-ready infrastructure resources
			CollectAndDumpInfraDiagnostics(t, context, config.WorkloadClusterNamespace, provisionedClusterName)

			t.Fatalf("Timeout after %v waiting for cluster.status.initialization.infrastructureProvisioned=true.\n"+
				"  kubectl --context %s -n %s get clusters.cluster.x-k8s.io %s -o yaml",
				elapsed.Round(time.Second), context, config.WorkloadClusterNamespace, provisionedClusterName)
		}

		// Use monitoring script to get cluster infrastructure status
		data, err := MonitorCluster(t, context, config.WorkloadClusterNamespace, provisionedClusterName)
		var provisioned bool
		var status string
		if err == nil && data.Cluster.InfrastructureProvisioned {
			provisioned = true
			status = "true"
		} else if err == nil {
			status = "false"
		} else {
			status = "<not set yet>"
		}

		if provisioned {
			PrintToTTY("✅ Cluster.Initialization.InfrastructureProvisioned is True (took %v)\n\n", elapsed.Round(time.Second))
			t.Logf("cluster.status.initialization.infrastructureProvisioned=true (took %v)", elapsed.Round(time.Second))
			return
		}

		// Fail-fast: check cluster phase and conditions for permanent failures
		if err == nil {
			if data.Cluster.Phase == ClusterPhaseFailed {
				PrintToTTY("\n❌ Cluster phase is Failed — aborting early\n\n")
				t.Fatalf("Cluster phase is 'Failed' — deployment cannot recover.\n\n"+
					"Check cluster status:\n"+
					"  kubectl --context %s -n %s get clusters.cluster.x-k8s.io %s -o yaml",
					context, config.WorkloadClusterNamespace, provisionedClusterName)
			}
			if failErr := CheckK8sConditionsForPermanentFailure(data.Cluster.Conditions); failErr != nil {
				PrintToTTY("\n❌ Permanent failure detected in Cluster conditions — aborting early\n")
				PrintToTTY("   %v\n\n", failErr)
				t.Fatalf("Permanent failure in Cluster conditions — deployment cannot recover.\n%v\n\n"+
					"Check cluster status:\n"+
					"  kubectl --context %s -n %s get clusters.cluster.x-k8s.io %s -o yaml",
					failErr, context, config.WorkloadClusterNamespace, provisionedClusterName)
			}
		}

		PrintToTTY("⏳ Cluster.Initialization.InfrastructureProvisioned: %s (elapsed %v)\n", status, elapsed.Round(time.Second))
		time.Sleep(pollInterval)
	}
}

// TestDeployment_VerifyClusterInfrastructureReady verifies CAPI Cluster InfrastructureReady condition becomes True.
// This follows Cluster.Initialization.InfrastructureProvisioned (step 10) in the deployment sequence.
func TestDeployment_VerifyClusterInfrastructureReady(t *testing.T) {
	config := NewTestConfig()

	SetupKubeconfig(t, config)

	context := config.GetKubeContext()
	provisionedClusterName := config.GetProvisionedClusterName()

	RequireClusterResource(t, context, config.WorkloadClusterNamespace, provisionedClusterName)

	timeout := 5 * time.Minute
	pollInterval := 10 * time.Second
	startTime := time.Now()

	PrintToTTY("\n=== Waiting for CAPI Cluster.InfrastructureReady ===\n")
	PrintToTTY("Cluster: %s | Namespace: %s\n", provisionedClusterName, config.WorkloadClusterNamespace)
	PrintToTTY("Command: kubectl --context %s -n %s get clusters.cluster.x-k8s.io %s -o jsonpath={.status.conditions[?(@.type=='InfrastructureReady')].status}\n\n",
		context, config.WorkloadClusterNamespace, provisionedClusterName)

	for {
		elapsed := time.Since(startTime)
		if elapsed > timeout {
			// Dump diagnostics for not-ready infrastructure resources
			CollectAndDumpInfraDiagnostics(t, context, config.WorkloadClusterNamespace, provisionedClusterName)

			t.Fatalf("Timeout after %v waiting for Cluster InfrastructureReady=True.\n"+
				"  kubectl --context %s -n %s get clusters.cluster.x-k8s.io %s -o yaml",
				elapsed.Round(time.Second), context, config.WorkloadClusterNamespace, provisionedClusterName)
		}

		// Use monitoring script to get cluster infrastructure ready condition
		data, err := MonitorCluster(t, context, config.WorkloadClusterNamespace, provisionedClusterName)
		var ready bool
		var status string
		if err == nil && data.Summary.InfrastructureReady {
			ready = true
			status = "True"
		} else if err == nil {
			status = "False"
		} else {
			status = "<not set yet>"
		}

		if ready {
			PrintToTTY("✅ Cluster.InfrastructureReady is True (took %v)\n\n", elapsed.Round(time.Second))
			t.Logf("Cluster InfrastructureReady=True (took %v)", elapsed.Round(time.Second))
			return
		}

		// Fail-fast: check cluster phase and conditions for permanent failures
		if err == nil {
			if data.Cluster.Phase == ClusterPhaseFailed {
				PrintToTTY("\n❌ Cluster phase is Failed — aborting early\n\n")
				t.Fatalf("Cluster phase is 'Failed' — deployment cannot recover.\n\n"+
					"Check cluster status:\n"+
					"  kubectl --context %s -n %s get clusters.cluster.x-k8s.io %s -o yaml",
					context, config.WorkloadClusterNamespace, provisionedClusterName)
			}
			if failErr := CheckK8sConditionsForPermanentFailure(data.Cluster.Conditions); failErr != nil {
				PrintToTTY("\n❌ Permanent failure detected in Cluster conditions — aborting early\n")
				PrintToTTY("   %v\n\n", failErr)
				t.Fatalf("Permanent failure in Cluster conditions — deployment cannot recover.\n%v\n\n"+
					"Check cluster status:\n"+
					"  kubectl --context %s -n %s get clusters.cluster.x-k8s.io %s -o yaml",
					failErr, context, config.WorkloadClusterNamespace, provisionedClusterName)
			}
		}

		PrintToTTY("⏳ Cluster.InfrastructureReady: %s (elapsed %v)\n", status, elapsed.Round(time.Second))
		time.Sleep(pollInterval)
	}
}

// TestDeployment_TagAWSResources tags AWS resources (CloudFormation stacks and VPCs) created
// by the CAPA controller with ownership metadata for stale resource detection and cleanup.
// Non-fatal: failures are logged as warnings since tagging is for cleanup convenience only.
func TestDeployment_TagAWSResources(t *testing.T) {
	config := NewTestConfig()

	if len(config.ResourceTags) == 0 {
		t.Skipf("No resource tags configured")
		return
	}

	if !CommandExists("aws") {
		t.Skipf("AWS CLI not available, skipping AWS resource tagging")
		return
	}

	if err := EnsureAWSCredentialsSet(t); err != nil {
		t.Skipf("Skipping AWS resource tagging: %v", err)
		return
	}

	if config.InfraProviderName != "rosa" {
		t.Skipf("AWS resource tagging only applies to ROSA provider")
		return
	}

	PrintToTTY("\n=== Tagging AWS Resources ===\n")

	region := config.Region

	PrintToTTY("Tagging CloudFormation stacks in %s...\n", region)
	if err := TagAWSCloudFormationStacks(t, config, region); err != nil {
		t.Logf("Warning: failed to tag CloudFormation stacks: %v", err)
	}

	PrintToTTY("Tagging CAPA VPCs in %s...\n", region)
	if err := TagAWSVPCs(t, config, region); err != nil {
		t.Logf("Warning: failed to tag VPCs: %v", err)
	}

	PrintToTTY("✅ AWS resource tagging completed\n\n")
}

// tagAzureADApplications finds and tags Azure AD Applications matching our prefix.
// AD Application tags are string arrays (not key-value pairs), so we add strings
// in the format "key:value" (e.g., "capi-test-user:cate").
func tagAzureADApplications(t *testing.T, config *TestConfig) {
	t.Helper()

	prefix := config.ClusterNamePrefix

	// Find AD apps matching our prefix
	output, err := RunCommandQuiet(t, "az", "ad", "app", "list",
		"--only-show-errors",
		"--filter", fmt.Sprintf("startswith(displayName, '%s')", prefix),
		"--query", "[].{appId: appId, displayName: displayName}",
		"-o", "json")
	if err != nil {
		t.Logf("Warning: could not list AD Applications: %v", err)
		return
	}

	var apps []struct {
		AppID       string `json:"appId"`
		DisplayName string `json:"displayName"`
	}
	if err := json.Unmarshal([]byte(output), &apps); err != nil {
		t.Logf("Warning: failed to parse AD Applications JSON output: %v", err)
		return
	}
	if len(apps) == 0 {
		t.Log("No Azure AD Applications found to tag")
		return
	}

	// Build tag strings for AD apps (string array format: "key:value")
	tagStrings := sortedTagPairs(config.ResourceTags, ":")
	tagsJSON, err := toJSONArray(tagStrings)
	if err != nil {
		t.Logf("Warning: %v — skipping AD Application tagging", err)
		return
	}

	for _, app := range apps {
		args := []string{"ad", "app", "update", "--id", app.AppID, "--set", fmt.Sprintf("tags=%s", tagsJSON)}
		if _, err := RunCommandQuiet(t, "az", args...); err != nil {
			t.Logf("Warning: could not tag AD Application %s (%s): %v", app.DisplayName, app.AppID, err)
		} else {
			PrintToTTY("  Tagged AD Application: %s\n", app.DisplayName)
		}
	}
	t.Logf("Tagged %d Azure AD Application(s)", len(apps))
}

// tagAzureServicePrincipals finds and tags Service Principals matching our prefix.
// SP tags use the same string array format as AD Applications.
func tagAzureServicePrincipals(t *testing.T, config *TestConfig) {
	t.Helper()

	prefix := config.ClusterNamePrefix

	// Find SPs matching our prefix
	output, err := RunCommandQuiet(t, "az", "ad", "sp", "list",
		"--only-show-errors",
		"--filter", fmt.Sprintf("startswith(displayName, '%s')", prefix),
		"--query", "[].{id: id, displayName: displayName}",
		"-o", "json")
	if err != nil {
		t.Logf("Warning: could not list Service Principals: %v", err)
		return
	}

	var sps []struct {
		ID          string `json:"id"`
		DisplayName string `json:"displayName"`
	}
	if err := json.Unmarshal([]byte(output), &sps); err != nil {
		t.Logf("Warning: failed to parse Service Principals JSON output: %v", err)
		return
	}
	if len(sps) == 0 {
		t.Log("No Service Principals found to tag")
		return
	}

	// Build tag strings for SPs (string array format: "key:value")
	tagStrings := sortedTagPairs(config.ResourceTags, ":")
	tagsJSON, err := toJSONArray(tagStrings)
	if err != nil {
		t.Logf("Warning: %v — skipping Service Principal tagging", err)
		return
	}

	for _, sp := range sps {
		args := []string{"ad", "sp", "update", "--id", sp.ID, "--set", fmt.Sprintf("tags=%s", tagsJSON)}
		if _, err := RunCommandQuiet(t, "az", args...); err != nil {
			t.Logf("Warning: could not tag Service Principal %s (%s): %v", sp.DisplayName, sp.ID, err)
		} else {
			PrintToTTY("  Tagged Service Principal: %s\n", sp.DisplayName)
		}
	}
	t.Logf("Tagged %d Service Principal(s)", len(sps))
}

// toJSONArray converts a string slice to a JSON array string.
func toJSONArray(items []string) (string, error) {
	data, err := json.Marshal(items)
	if err != nil {
		return "", fmt.Errorf("failed to marshal tag array: %w", err)
	}
	return string(data), nil
}

// stallProgressState tracks deployment progress for stall detection.
// Uses only comparable types so Go's == operator works for change detection.
type stallProgressState struct {
	cpReady             bool
	cpState             string
	mpReadyReplicas     int
	mpProvisioningState string
	infraTotalResources int
	infraResourceReady  int
	infraComplete       bool
}

// stallResult holds the outcome of stall phase detection.
type stallResult struct {
	stalled          bool
	effectiveTimeout time.Duration
	phase            string
	stallDuration    time.Duration
}

// detectStallPhase determines whether the deployment has stalled and which phase it is in.
// Infrastructure phase uses the configured timeout; post-infrastructure phase (infra done,
// waiting for HCP) uses 2x the configured timeout since HCP provisioning is opaque.
func detectStallPhase(stallEnabled bool, stallTimeout time.Duration, stallDuration time.Duration, currentProgress stallProgressState) stallResult {
	if !stallEnabled {
		return stallResult{}
	}

	effectiveTimeout := stallTimeout
	phase := "infrastructure"
	if currentProgress.infraComplete && !currentProgress.cpReady {
		effectiveTimeout = stallTimeout * 2
		phase = "post-infrastructure"
	}

	return stallResult{
		stalled:          stallDuration > effectiveTimeout,
		effectiveTimeout: effectiveTimeout,
		phase:            phase,
		stallDuration:    stallDuration,
	}
}

// checkStallTimeout fails the test if no deployment progress has been made within the stall timeout.
// Uses two-phase detection via detectStallPhase.
// Safe to call from error-recovery paths (e.g., monitor script failure) where status data is unavailable.
func checkStallTimeout(t *testing.T, stallEnabled bool, stallTimeout time.Duration, lastProgressTime time.Time, lastProgress, currentProgress stallProgressState, context, namespace, clusterName string) {
	t.Helper()

	result := detectStallPhase(stallEnabled, stallTimeout, time.Since(lastProgressTime), currentProgress)
	if !result.stalled {
		return
	}

	infraStatus := fmt.Sprintf("%d/%d", lastProgress.infraResourceReady, lastProgress.infraTotalResources)
	if lastProgress.infraComplete {
		infraStatus += " (done)"
	}

	PrintToTTY("\n❌ Deployment stalled: no progress for %v (%s phase, timeout: %v)\n", result.stallDuration.Round(time.Second), result.phase, result.effectiveTimeout)
	PrintToTTY("   Infrastructure: %s\n", infraStatus)
	PrintToTTY("   Blocked on: ControlPlane.Ready=%v, MachinePool replicas=%d, ProvisioningState=%q\n\n",
		lastProgress.cpReady, lastProgress.mpReadyReplicas, lastProgress.mpProvisioningState)

	CollectAndDumpInfraDiagnostics(t, context, namespace, clusterName)

	t.Fatalf("Deployment stalled: no progress for %v (%s phase, stall timeout: %v).\n"+
		"  Infrastructure: %s\n"+
		"  ControlPlane ready: %v\n"+
		"  ControlPlane state: %s\n"+
		"  MachinePool ready replicas: %d\n"+
		"  MachinePool provisioning state: %s\n\n"+
		"This usually indicates an infrastructure-side issue (e.g., ARO HCP stuck in Reconciling).\n"+
		"Check the cloud provider's service health dashboard.\n\n"+
		"To increase stall timeout: export DEPLOYMENT_STALL_TIMEOUT=45m\n"+
		"To disable stall detection: export DEPLOYMENT_STALL_TIMEOUT=0",
		result.stallDuration.Round(time.Second), result.phase, result.effectiveTimeout,
		infraStatus,
		lastProgress.cpReady, lastProgress.cpState,
		lastProgress.mpReadyReplicas, lastProgress.mpProvisioningState)
}
