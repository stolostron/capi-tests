package test

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestDeletion_DeleteHCPDiagnosticSetting removes the setting while the parent is still queryable.
func TestDeletion_DeleteHCPDiagnosticSetting(t *testing.T) {
	cleanupHCPDiagnostics(t, diagnosticSettingConfig(t))
}

func cleanupHCPDiagnostics(t *testing.T, config *TestConfig) {
	t.Helper()
	served := diagnosticKubectl(t, config, "get", "crd", diagnosticResource, "--ignore-not-found", "-o", "name") != ""
	if served {
		diagnosticKubectl(t, config, "delete", diagnosticResource, diagnosticSettingName(config),
			"--ignore-not-found", "--wait=true", "--timeout="+config.ASOControllerTimeout.String())
	}
	if err := EnsureAzureCliLogin(t); err != nil {
		t.Fatalf("authenticating Azure CLI for diagnostic cleanup: %v", err)
	}
	// Release both destinations after finalization even if the Azure read-back fails.
	if diagnosticResourceGroupExists(t, config) {
		defer deleteDiagnosticStorage(t, config)
		defer deleteDiagnosticEventHubNamespace(t, config)
	}
	if !served {
		return
	}
	_, resourceID := diagnosticHCP(t, config)
	if resourceID == "" {
		t.Log("HCP has no Azure resource ID; finished Kubernetes cleanup")
		return
	}
	// ARM list can briefly lag behind ASO finalization.
	policy := RetryPolicy{MaxAttempts: 6, InitialDelay: 2 * time.Second, MaxDelay: 10 * time.Second}
	err := policy.Execute(func() error {
		count := diagnosticAzure(t, "list", "--resource", resourceID, "--query",
			"length(not_null(value, @)[?name=='"+diagnosticAzureName+"'])", "-o", "tsv")
		if count != "0" {
			return fmt.Errorf("expected zero Azure settings named %s on %s, got %q", diagnosticAzureName, resourceID, count)
		}
		return nil
	}, func(error) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
}

func diagnosticResourceGroupExists(t *testing.T, config *TestConfig) bool {
	t.Helper()
	if err := resolveHCPSubscriptionID(t, config); err != nil {
		t.Fatal(err)
	}
	// A repeated teardown can run after the run's entire resource group has been removed.
	exists, err := RunCommand(t, "az", "group", "exists", "--subscription", config.AzureSubscriptionID,
		"--name", config.ResourceGroupName, "--only-show-errors", "-o", "json")
	if err != nil {
		t.Fatalf("checking diagnostic resource group: %v: %s", err, exists)
	}
	return exists == "true"
}

func deleteDiagnosticStorage(t *testing.T, config *TestConfig) {
	t.Helper()
	account := findDiagnosticResource(t, config, "storage", "account", diagnosticAccountName(config))
	if account == nil {
		return
	}
	output, err := RunCommand(t, "az", "storage", "account", "delete", "--ids", account.ID, "--yes", "--only-show-errors")
	if err != nil {
		t.Fatalf("deleting diagnostic storage account %s: %v: %s", account.ID, err, output)
	}
}

func deleteDiagnosticEventHubNamespace(t *testing.T, config *TestConfig) {
	t.Helper()
	namespace := findDiagnosticResource(t, config, "eventhubs", "namespace", diagnosticEventHubNamespace(config))
	if namespace == nil {
		return
	}
	// Azure removes the event hub and its namespace authorization rule with the namespace.
	output, err := RunCommand(t, "az", "eventhubs", "namespace", "delete", "--ids", namespace.ID, "--only-show-errors")
	if err != nil {
		t.Fatalf("deleting diagnostic Event Hubs namespace %s: %v: %s", namespace.ID, err, output)
	}
}

// TestDeletion_DeleteCluster tests deleting the workload cluster from the management cluster.
// This initiates the deletion by removing the Cluster resource, which triggers
// CAPI to clean up all associated resources including cloud provider resources.
func TestDeletion_DeleteCluster(t *testing.T) {
	// Check if config initialization failed
	if configError != nil {
		t.Fatalf("Configuration initialization failed: %s", *configError)
	}

	config := NewTestConfig()

	// Set KUBECONFIG for external cluster mode
	SetupKubeconfig(t, config)

	context := config.GetKubeContext()

	// Get the provisioned cluster name from the cluster YAML
	provisionedClusterName := config.GetProvisionedClusterName()

	PrintTestHeader(t, "TestDeletion_DeleteCluster",
		"Delete the workload cluster from the management cluster")

	// Check if cluster exists before attempting deletion
	_, err := RunCommand(t, "kubectl", "--context", context, "-n", config.WorkloadClusterNamespace,
		"get", capiClusterResource, provisionedClusterName)
	if err != nil {
		PrintToTTY("⚠️  Cluster '%s' not found in namespace '%s'\n", provisionedClusterName, config.WorkloadClusterNamespace)
		t.Skipf("Cluster '%s' not found (may not have been deployed or already deleted)", provisionedClusterName)
	}

	PrintToTTY("📋 Cluster '%s' found in namespace '%s'\n", provisionedClusterName, config.WorkloadClusterNamespace)
	PrintToTTY("🗑️  Initiating cluster deletion...\n\n")
	t.Logf("Deleting cluster '%s' from namespace '%s'", provisionedClusterName, config.WorkloadClusterNamespace)

	// ROSA-specific deletion: Delete ROSAControlPlane first to avoid minimum replica constraint errors
	// ROSA enforces minimum 2 replicas across all machine pools, so deleting machine pools individually fails
	// Deleting the control plane first triggers proper cluster deletion in AWS
	if config.HasProvider("rosa") {
		controlPlaneName := config.GetProvisionedControlPlaneName()

		// Check if ROSAControlPlane exists and whether it's already being deleted
		output, cpErr := RunCommandQuiet(t, "kubectl", "--context", context, "-n", config.WorkloadClusterNamespace,
			"get", "rosacontrolplane", controlPlaneName, "-o", "jsonpath={.metadata.deletionTimestamp}")
		if cpErr == nil {
			if strings.TrimSpace(output) != "" {
				PrintToTTY("⏳ ROSAControlPlane '%s' already being deleted (deletionTimestamp set)\n", controlPlaneName)
				t.Logf("ROSAControlPlane '%s' already has deletionTimestamp, skipping delete", controlPlaneName)
			} else {
				// Not deleting yet, initiate deletion
				PrintToTTY("🗑️  Deleting ROSAControlPlane '%s' first...\n", controlPlaneName)
				t.Logf("Deleting ROSAControlPlane '%s' before cluster", controlPlaneName)

				cpOutput, err := RunCommand(t, "kubectl", "--context", context, "-n", config.WorkloadClusterNamespace,
					"delete", "rosacontrolplane", controlPlaneName, "--wait=false")
				if err != nil {
					PrintToTTY("⚠️  Failed to delete ROSAControlPlane: %v\n", err)
					t.Logf("Warning: Failed to delete ROSAControlPlane: %v\nOutput: %s", err, cpOutput)
				} else {
					PrintToTTY("✅ ROSAControlPlane deletion initiated\n")
					t.Logf("ROSAControlPlane deletion initiated: %s", cpOutput)
				}
			}
		}
	}

	// Delete the cluster resource - this triggers cascading deletion of all related resources
	// Use --wait=false to return immediately so the next test can monitor deletion progress
	PrintToTTY("🗑️  Deleting Cluster resource...\n")
	output, err := RunCommand(t, "kubectl", "--context", context, "-n", config.WorkloadClusterNamespace,
		"delete", capiClusterResource, provisionedClusterName, "--wait=false")
	if err != nil {
		PrintToTTY("❌ Failed to delete cluster: %v\n", err)
		PrintToTTY("Output: %s\n\n", output)
		t.Fatalf("Failed to delete cluster '%s': %v\nOutput: %s", provisionedClusterName, err, output)
	}

	PrintToTTY("✅ Cluster deletion initiated\n")
	PrintToTTY("Output: %s\n\n", output)
	t.Logf("Cluster deletion initiated: %s", output)
}

// TestDeletion_WaitForClusterDeletion waits for the cluster to be fully deleted.
// This monitors the cluster resource until it no longer exists, showing detailed
// progress information about all resources being deleted.
func TestDeletion_WaitForClusterDeletion(t *testing.T) {
	config := NewTestConfig()

	// Set KUBECONFIG for external cluster mode
	SetupKubeconfig(t, config)

	context := config.GetKubeContext()

	// Get the provisioned cluster name from the cluster YAML
	provisionedClusterName := config.GetProvisionedClusterName()

	// Azure resource group name (only for ARO provider)
	resourceGroup := ""
	if config.HasProvider("aro") {
		resourceGroup = config.ResourceGroupName
	}

	PrintTestHeader(t, "TestDeletion_WaitForClusterDeletion",
		"Wait for cluster resource to be fully deleted")

	timeout := config.ClusterDeletionTimeout
	pollInterval := 30 * time.Second
	startTime := time.Now()

	PrintToTTY("⏳ Waiting for cluster '%s' to be deleted...\n", provisionedClusterName)
	PrintToTTY("Namespace: %s | Timeout: %v | Poll interval: %v\n", config.WorkloadClusterNamespace, timeout, pollInterval)
	if resourceGroup != "" {
		PrintToTTY("Azure Resource Group: %s\n", resourceGroup)
	}
	PrintToTTY("\n")
	t.Logf("Waiting for cluster '%s' deletion (namespace: %s, timeout: %v)...", provisionedClusterName, config.WorkloadClusterNamespace, timeout)

	// Resolve clusterctl for diagnostics during deletion monitoring
	clusterctlPath, hasClusterctl := ResolveClusterctlPath(config)
	if hasClusterctl {
		PrintToTTY("📊 clusterctl available for deletion diagnostics: %s\n\n", clusterctlPath)
	} else {
		PrintToTTY("ℹ️  clusterctl not available — skipping clusterctl diagnostics\n\n")
	}

	var lastStatus DeletionResourceStatus
	statusSnapshot := NewStatusSnapshot()
	iteration := 0
	for {
		elapsed := time.Since(startTime)
		remaining := timeout - elapsed

		if elapsed > timeout {
			PrintToTTY("\n❌ Timeout waiting for cluster deletion after %v\n\n", elapsed.Round(time.Second))

			// === Diagnostic dump on timeout ===
			PrintToTTY("=== DELETION TIMEOUT DIAGNOSTICS ===\n\n")
			t.Logf("=== Deletion timeout diagnostics ===")

			// 1. clusterctl describe
			if hasClusterctl {
				PrintToTTY("--- clusterctl describe (timeout snapshot) ---\n")
				clOutput, clErr := RunCommandQuiet(t, clusterctlPath, "describe", "cluster",
					provisionedClusterName, "-n", config.WorkloadClusterNamespace, "--show-conditions=all")
				if clErr == nil {
					PrintToTTY("%s\n", clOutput)
					t.Logf("clusterctl describe at timeout:\n%s", clOutput)
				} else {
					PrintToTTY("clusterctl describe failed: %v\n\n", clErr)
					t.Logf("clusterctl describe at timeout failed: %v", clErr)
				}
			}

			// 2. Controller log summaries + save to results dir
			PrintToTTY("--- Controller logs (timeout snapshot) ---\n")
			summaries := GetAllControllerLogSummaries(t, context)
			resultsDir := GetResultsDir()
			summaries = SaveAllControllerLogs(t, context, resultsDir, summaries)
			PrintToTTY("%s", FormatControllerLogSummaries(summaries))
			t.Logf("Controller logs saved to %s", resultsDir)

			// 3. Finalizer details (reuse from last GetDeletionResourceStatus call)
			if len(lastStatus.ClusterFinalizers) > 0 {
				PrintToTTY("--- Active finalizers ---\n%s\n\n", strings.Join(lastStatus.ClusterFinalizers, ", "))
				t.Logf("Active finalizers at timeout: %s", strings.Join(lastStatus.ClusterFinalizers, ", "))
			}

			PrintToTTY("=== END DIAGNOSTICS ===\n\n")

			// Build provider-agnostic troubleshooting message
			controlPlaneResource := "controlplane"
			cleanupCommand := "make clean"
			additionalSteps := ""

			if config.HasProvider("aro") {
				controlPlaneResource = "arocontrolplane"
				cleanupCommand = "make clean-azure"
				if resourceGroup != "" {
					additionalSteps = fmt.Sprintf("  4. Check Azure resource group: az group show --name %s 2>/dev/null\n", resourceGroup)
				}
			} else if config.HasProvider("rosa") {
				controlPlaneResource = "rosacontrolplane"
			}

			t.Errorf("Timeout waiting for cluster '%s' to be deleted after %v.\n\n"+
				"Troubleshooting steps:\n"+
				"  1. Check cluster status: kubectl --context %s -n %s get clusters.cluster.x-k8s.io %s -o yaml\n"+
				"  2. Check for stuck finalizers: kubectl --context %s -n %s get clusters.cluster.x-k8s.io %s -o jsonpath='{.metadata.finalizers}'\n"+
				"  3. Check remaining CAPI resources: kubectl --context %s -n %s get %s,machinepool\n"+
				"%s\n"+
				"Common causes:\n"+
				"  - Cloud resource deletion taking longer than expected\n"+
				"  - Finalizers blocking resource deletion\n"+
				"  - Cloud resources stuck in 'Deleting' state\n\n"+
				"To increase timeout: export DEPLOYMENT_TIMEOUT=60m\n"+
				"To manually clean up:\n"+
				"  %s",
				provisionedClusterName, elapsed.Round(time.Second),
				context, config.WorkloadClusterNamespace, provisionedClusterName,
				context, config.WorkloadClusterNamespace, provisionedClusterName,
				context, config.WorkloadClusterNamespace, controlPlaneResource,
				additionalSteps,
				cleanupCommand)
			return
		}

		iteration++

		// Get comprehensive deletion status
		lastStatus = GetDeletionResourceStatus(t, context, config.WorkloadClusterNamespace, provisionedClusterName, resourceGroup)

		// Check if cluster is fully deleted
		if !lastStatus.ClusterExists {
			PrintToTTY("\n✅ Cluster '%s' has been deleted (took %v)\n\n", provisionedClusterName, elapsed.Round(time.Second))
			t.Logf("Cluster '%s' deleted successfully (took %v)", provisionedClusterName, elapsed.Round(time.Second))

			// Show final status
			PrintToTTY("%s", FormatDeletionProgress(lastStatus))
			return
		}

		// Report detailed deletion progress
		if statusSnapshot.Changed("deletion", FormatDeletionProgress(lastStatus)) {
			ReportDeletionProgress(t, iteration, elapsed, remaining, lastStatus)
		} else {
			// Unchanged: concise heartbeat only
			ReportProgress(t, iteration, elapsed, remaining, elapsed+remaining)
		}

		// clusterctl describe on every iteration for live CAPI resource tree
		if hasClusterctl {
			clOutput, clErr := RunCommandQuiet(t, clusterctlPath, "describe", "cluster",
				provisionedClusterName, "-n", config.WorkloadClusterNamespace, "--show-conditions=all")
			if clErr == nil {
				PrintToTTY("\n--- clusterctl describe ---\n%s\n", clOutput)
				t.Logf("clusterctl describe:\n%s", clOutput)
			} else {
				t.Logf("clusterctl describe failed (may be expected during deletion): %v", clErr)
			}
		}

		time.Sleep(pollInterval)
	}
}

// TestDeletion_VerifyControlPlaneDeletion verifies the control plane resource is deleted.
func TestDeletion_VerifyControlPlaneDeletion(t *testing.T) {
	config := NewTestConfig()

	// Set KUBECONFIG for external cluster mode
	SetupKubeconfig(t, config)

	context := config.GetKubeContext()
	provisionedClusterName := config.GetProvisionedClusterName()

	PrintTestHeader(t, "TestDeletion_VerifyControlPlaneDeletion",
		"Verify control plane resource is deleted")

	// Use monitor script to get cluster status
	data, err := MonitorCluster(t, context, config.WorkloadClusterNamespace, provisionedClusterName)
	if err != nil {
		// Check if this is "not found" (deletion complete) vs. a real error
		errMsg := err.Error()
		if strings.Contains(strings.ToLower(errMsg), "not found") ||
			strings.Contains(strings.ToLower(errMsg), "notfound") {
			// Cluster not found - deletion complete
			PrintToTTY("✅ Cluster not found - all resources deleted\n\n")
			t.Log("Cluster not found - control plane deletion verified")
			return
		}
		// Real error - not just "not found"
		PrintToTTY("⚠️  Error checking cluster status: %v\n\n", err)
		t.Logf("Warning: Could not verify control plane deletion: %v", err)
		return
	}

	// Check if control plane exists
	if data.ControlPlane.Name == "" {
		PrintToTTY("✅ No control plane resources found (deleted successfully)\n\n")
		t.Log("No control plane resources found - deletion successful")
	} else {
		PrintToTTY("⚠️  %s resource still exists: %s\n\n", data.ControlPlane.Kind, data.ControlPlane.Name)
		t.Logf("Warning: %s resource still exists: %s", data.ControlPlane.Kind, data.ControlPlane.Name)
	}
}

// TestDeletion_VerifyMachinePoolDeletion verifies machine pool resources are deleted.
func TestDeletion_VerifyMachinePoolDeletion(t *testing.T) {
	config := NewTestConfig()

	// Set KUBECONFIG for external cluster mode
	SetupKubeconfig(t, config)

	context := config.GetKubeContext()
	provisionedClusterName := config.GetProvisionedClusterName()

	PrintTestHeader(t, "TestDeletion_VerifyMachinePoolDeletion",
		"Verify machine pool resources are deleted")

	// Use monitor script to get cluster status
	data, err := MonitorCluster(t, context, config.WorkloadClusterNamespace, provisionedClusterName)
	if err != nil {
		// Check if this is "not found" (deletion complete) vs. a real error
		errMsg := err.Error()
		if strings.Contains(strings.ToLower(errMsg), "not found") ||
			strings.Contains(strings.ToLower(errMsg), "notfound") {
			// Cluster not found - deletion complete
			PrintToTTY("✅ Cluster not found - all resources deleted\n\n")
			t.Log("Cluster not found - machine pool deletion verified")
			return
		}
		// Real error - not just "not found"
		PrintToTTY("⚠️  Error checking cluster status: %v\n\n", err)
		t.Logf("Warning: Could not verify machine pool deletion: %v", err)
		return
	}

	// Check if machine pools exist
	machinePoolCount := len(data.MachinePools)
	if machinePoolCount == 0 {
		PrintToTTY("✅ No MachinePool resources found (deleted successfully)\n\n")
		t.Log("No MachinePool resources found - deletion successful")
	} else {
		PrintToTTY("⚠️  MachinePool resources still exist: %d remaining\n", machinePoolCount)
		for _, mp := range data.MachinePools {
			PrintToTTY("  - %s\n", mp.Name)
		}
		PrintToTTY("\n")
		t.Logf("Warning: %d MachinePool resources still exist", machinePoolCount)
	}
}

// TestDeletion_VerifyAzureResourcesDeletion verifies Azure resources are cleaned up.
// This checks if the Azure resource group still exists after cluster deletion.
// This test is ARO-specific and skipped for other providers.
func TestDeletion_VerifyAzureResourcesDeletion(t *testing.T) {
	config := NewTestConfig()

	// Skip for non-ARO providers
	if !config.HasProvider("aro") {
		t.Skip("Skipping ARO-specific test (Azure resource group verification is ARO-specific)")
	}

	PrintTestHeader(t, "TestDeletion_VerifyAzureResourcesDeletion",
		"Verify Azure resources are cleaned up")

	// Check if Azure CLI is available
	if !CommandExists("az") {
		PrintToTTY("⚠️  Azure CLI not available - skipping Azure resource verification\n\n")
		t.Skip("Azure CLI not available")
	}

	// Check if logged in
	_, err := RunCommandQuiet(t, "az", "account", "show")
	if err != nil {
		PrintToTTY("⚠️  Not logged in to Azure CLI - skipping Azure resource verification\n\n")
		t.Skip("Not logged in to Azure CLI")
	}

	resourceGroup := config.ResourceGroupName

	PrintToTTY("Checking Azure resource group '%s'...\n", resourceGroup)
	t.Logf("Checking if Azure resource group '%s' still exists", resourceGroup)

	// Check if resource group exists
	_, err = RunCommandQuiet(t, "az", "group", "show", "--name", resourceGroup)
	if err != nil {
		// Resource group doesn't exist or we can't access it - this is expected after deletion
		if strings.Contains(strings.ToLower(err.Error()), "not found") ||
			strings.Contains(strings.ToLower(err.Error()), "could not be found") {
			PrintToTTY("✅ Resource group '%s' has been deleted\n\n", resourceGroup)
			t.Logf("Resource group '%s' has been deleted successfully", resourceGroup)
			return
		}
		// Some other error - might be transient
		PrintToTTY("⚠️  Could not check resource group status: %v\n\n", err)
		t.Logf("Warning: Could not verify resource group deletion: %v", err)
		return
	}

	// Resource group still exists - check if it has any resources
	PrintToTTY("⚠️  Resource group '%s' still exists\n", resourceGroup)
	t.Logf("Warning: Resource group '%s' still exists after cluster deletion", resourceGroup)

	// List resources in the group
	output, err := RunCommand(t, "az", "resource", "list", "--resource-group", resourceGroup, "--output", "table")
	if err == nil && strings.TrimSpace(output) != "" {
		PrintToTTY("Remaining resources in resource group:\n%s\n\n", output)
		t.Logf("Resources still in resource group '%s':\n%s", resourceGroup, output)
	} else {
		PrintToTTY("ℹ️  Resource group exists but appears empty or is being deleted\n\n")
		t.Log("Resource group exists but appears empty or is being deleted")
	}
}

// TestDeletion_DeleteManagementClusterK8sTestNamespace deletes the workload cluster namespace after all resources
// have been deleted. Each test run creates a unique namespace (e.g., capz-test-20260202-135526)
// that must be cleaned up to prevent namespace accumulation on the management cluster.
func TestDeletion_DeleteManagementClusterK8sTestNamespace(t *testing.T) {
	config := NewTestConfig()

	SetupKubeconfig(t, config)

	context := config.GetKubeContext()

	PrintTestHeader(t, "TestDeletion_DeleteManagementClusterK8sTestNamespace",
		"Delete workload cluster namespace from management cluster")

	// Check if namespace exists
	output, err := RunCommandQuiet(t, "kubectl", "--context", context,
		"get", "namespace", config.WorkloadClusterNamespace)
	if err != nil {
		errMsg := strings.ToLower(output + " " + err.Error())
		if strings.Contains(errMsg, "not found") || strings.Contains(errMsg, "notfound") {
			PrintToTTY("Namespace '%s' not found (already deleted or never created)\n\n", config.WorkloadClusterNamespace)
			t.Skipf("Namespace '%s' not found", config.WorkloadClusterNamespace)
		}
		t.Fatalf("Failed to check namespace '%s': %v (output: %s)", config.WorkloadClusterNamespace, err, output)
	}

	// Check if namespace still has CAPI resources (safety check)
	resources, resErr := GetManagementClusterK8sTestNamespaceResources(t, context, config.WorkloadClusterNamespace)
	if resErr != nil {
		PrintToTTY("⚠️  Could not list resources in namespace '%s': %v\n\n", config.WorkloadClusterNamespace, resErr)
		t.Logf("Warning: failed to list namespace resources before deletion: %v", resErr)
	} else if resources != "" {
		PrintToTTY("⚠️  Namespace '%s' still contains resources:\n%s\n\n", config.WorkloadClusterNamespace, resources)
		t.Logf("Warning: namespace still contains resources, proceeding with deletion anyway")
	}

	PrintToTTY("Deleting namespace '%s'...\n", config.WorkloadClusterNamespace)
	t.Logf("Deleting namespace '%s'", config.WorkloadClusterNamespace)

	output, err = RunCommand(t, "kubectl", "--context", context,
		"delete", "namespace", config.WorkloadClusterNamespace, "--wait=true", "--timeout=5m")
	if err != nil {
		errMsg := strings.ToLower(output + " " + err.Error())
		if strings.Contains(errMsg, "not found") || strings.Contains(errMsg, "notfound") {
			PrintToTTY("Namespace '%s' already deleted\n\n", config.WorkloadClusterNamespace)
			t.Logf("Namespace '%s' already deleted before delete call completed", config.WorkloadClusterNamespace)
			return
		}
		PrintToTTY("❌ Failed to delete namespace: %v\n", err)
		PrintToTTY("Output: %s\n\n", output)
		t.Fatalf("Failed to delete namespace '%s': %v\nOutput: %s\n\n"+
			"Troubleshooting:\n"+
			"  1. Check for stuck finalizers: kubectl --context %s get namespace %s -o yaml\n"+
			"  2. Manual cleanup: kubectl --context %s delete namespace %s",
			config.WorkloadClusterNamespace, err, output,
			context, config.WorkloadClusterNamespace,
			context, config.WorkloadClusterNamespace)
	}

	PrintToTTY("✅ Namespace '%s' deleted successfully\n\n", config.WorkloadClusterNamespace)
	t.Logf("Deleted namespace: %s", config.WorkloadClusterNamespace)
}

// TestDeletion_Summary provides a summary of the deletion process.
func TestDeletion_Summary(t *testing.T) {
	config := NewTestConfig()

	// Set KUBECONFIG for external cluster mode
	SetupKubeconfig(t, config)

	context := config.GetKubeContext()
	provisionedClusterName := config.GetProvisionedClusterName()

	PrintTestHeader(t, "TestDeletion_Summary",
		"Summary of cluster deletion status")

	PrintToTTY("=== Deletion Summary ===\n\n")

	// Use monitor script to get cluster status
	data, err := MonitorCluster(t, context, config.WorkloadClusterNamespace, provisionedClusterName)
	if err != nil {
		// Check if this is "not found" (deletion complete) vs. a real error
		errMsg := err.Error()
		if strings.Contains(strings.ToLower(errMsg), "not found") ||
			strings.Contains(strings.ToLower(errMsg), "notfound") {
			// Cluster not found - deletion complete
			PrintToTTY("✅ Workload cluster deleted successfully\n")
			PrintToTTY("✅ All CAPI resources deleted\n")
		} else {
			// Real error - not just "not found"
			PrintToTTY("⚠️  Could not verify deletion status: %v\n", err)
			t.Logf("Warning: Could not verify deletion status: %v", err)
		}
	} else {
		// Cluster still exists
		PrintToTTY("⚠️  Cluster still exists (Phase: %s)\n", data.Summary.Phase)

		// Check control plane
		if data.ControlPlane.Name != "" {
			PrintToTTY("⚠️  %s resource remains: %s\n", data.ControlPlane.Kind, data.ControlPlane.Name)
		}

		// Check machine pools
		machinePoolCount := len(data.MachinePools)
		if machinePoolCount > 0 {
			PrintToTTY("⚠️  %d MachinePool resource(s) remain\n", machinePoolCount)
		}
	}

	// Check namespace status
	nsOutput, nsErr := RunCommandQuiet(t, "kubectl", "--context", context,
		"get", "namespace", config.WorkloadClusterNamespace)
	if nsErr != nil {
		errMsg := strings.ToLower(nsOutput + " " + nsErr.Error())
		if strings.Contains(errMsg, "not found") || strings.Contains(errMsg, "notfound") {
			PrintToTTY("✅ Namespace '%s' deleted\n", config.WorkloadClusterNamespace)
		} else {
			PrintToTTY("⚠️  Could not determine namespace status: %v\n", nsErr)
		}
	} else {
		PrintToTTY("⚠️  Namespace '%s' still exists\n", config.WorkloadClusterNamespace)
	}

	// Summary message
	PrintToTTY("\n=== Deletion Test Complete ===\n\n")
	t.Log("Deletion test phase completed")
}
