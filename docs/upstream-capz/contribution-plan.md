# Prioritized CAPZ test contribution plan

Part of the [ARO-24157 analysis](README.md), for implementation under
[ARO-24156](https://redhat.atlassian.net/browse/ARO-24156).
Priorities below express implementation order, not existing Jira priorities.
Effort and CI duration must be measured during implementation.

## Coverage selection

The source references point to current executable tests, not the historical
counts in `docs/test-analysis`. Upstream filenames refer to the pinned revision
listed in the [framework analysis](README.md#evidence-and-scope).

| Priority / scenario | Internal evidence | Existing upstream coverage and proposed contribution | Acceptance evidence / dependency |
|---------------------|-------------------|------------------------------------------------------|----------------------------------|
| P0: ARO lifecycle smoke | [deployment](../../test/05_deploy_crs_test.go): `TestDeployment_WaitForControlPlane`, `TestDeployment_VerifyAROClusterReady`, `TestDeployment_VerifyClusterProvisioned`, `TestDeployment_VerifyClusterInfrastructureReady` | AKS/self-managed creation already exists in `azure_test.go`; no ARO flavor/API was found. Once supported, add one ARO scenario using clusterctl templates, ARO-specific waiters, and existing lifecycle cleanup. | CAPI and ARO control-plane/infrastructure readiness converge within configured intervals; expected workers become Ready. Blocked on accepted ARO API/controllers, registered schemes, templates, identity/service prerequisites, subscription, and CI ownership. |
| P0: usable kubeconfig and Ready workers | [verification](../../test/06_verification_test.go): `TestVerification_RetrieveKubeconfig`, `TestVerification_ClusterNodes` | Cluster proxies and CAPI waiters already cover much of this. Extend the ARO smoke scenario only for the hosted-control-plane-before-workers gap; reuse existing framework checks before adding a helper. | Secret has a nonempty kubeconfig, workload API is reachable, desired worker count is observed, and every selected worker is Ready. Node existence alone is insufficient. Depends on ARO smoke fixture. |
| P0: deletion and owned-resource leak detection | [deletion](../../test/07_deletion_test.go): `TestDeletion_WaitForClusterDeletion`, `TestDeletion_VerifyControlPlaneDeletion`, `TestDeletion_VerifyMachinePoolDeletion`, `TestDeletion_VerifyAzureResourcesDeletion` | `common.go` already deletes clusters, namespaces, and checks resource-group absence. Extend only for ARO-owned resources/finalizers outside those guarantees. | After deletion, owned CAPI/ARO/ASO objects and owned Azure resources are absent within bounds. Shared identities/VNets survive. Failed creation also reaches cleanup; independent Azure checks confirm absence. Depends on provider ownership contract. |
| P1: infrastructure readiness and failure diagnostics | [deployment](../../test/05_deploy_crs_test.go): `TestDeployment_VerifyInfrastructureResources`; [controller log summaries](../../test/06_verification_test.go): `TestVerification_ControllerLogSummary` | `azure_clusterproxy.go`, `AzureLogCollector`, and `dumpSpecResourcesAndCleanup` already collect diagnostics. Add only missing ARO/ASO conditions/events or resource types. | A controlled failure yields actionable conditions and collected resources before cleanup, without secrets in published artifacts. Do not make absence of error-like log text a readiness oracle. Depends on agreed ARO resource kinds and redaction review. |
| P1: ExternalAuth readiness | [deployment](../../test/05_deploy_crs_test.go): `TestDeployment_WaitForExternalAuthReady` | No corresponding ARO scenario was found. Propose a helper under an opt-in ARO scenario once the upstream resource exists. | Required ExternalAuth condition converges; failure includes reason/message. Authentication behavior needs a separate authorized identity fixture; Ready alone does not prove login works. Depends on CRD, supported issuer, credentials, and CI feasibility. |
| P1: HCP diagnostic settings | [deployment](../../test/05_deploy_crs_test.go): `TestDeployment_VerifyHCPDiagnosticSetting`; [deletion](../../test/07_deletion_test.go): `TestDeletion_DeleteHCPDiagnosticSetting` | No ARO/HCP equivalent was found. Include only if provisioning these settings belongs to the accepted provider contract, with SDK assertions and explicit cleanup ownership. | Expected setting targets the owned HCP resource, has the configured destination/categories, and is removed according to the ownership contract. Depends on service permissions, destination fixture, and maintainer acceptance. |
| P2: ownership/tag preservation | [deployment](../../test/05_deploy_crs_test.go): `TestDeployment_TagAzureResources` | `aks_tags.go` already exercises additional tags and preserves the cleanup `creationTimestamp`. Internal run tags are test-harness behavior, not automatically a provider requirement. Add a regression only for a demonstrated provider tag-preservation gap. | Configured provider tags reconcile without removing unrelated/sweeper tags; restore modified state. Can be independent of ARO if a reproducible existing-provider defect is found. |
| Keep internal: prerequisites, installer, MCE, local state | [dependencies](../../test/01_check_dependencies_test.go), [setup](../../test/02_setup_test.go), [management](../../test/03_cluster_test.go), [generation](../../test/04_generate_yamls_test.go), [cleanup](../../test/08_cleanup_test.go), [teardown](../../test/09_teardown_test.go) | CLI discovery, installer clones/scripts, generated local files, persisted run context, MCE component toggles, local Kind teardown, and AD cleanup scripts validate our integration. Upstream already owns its bootstrap/provider setup. | Continue validating here. Do not introduce `cluster-api-installer`, MCE, or this suite's environment/config system into CAPZ e2e. |
| Keep internal unless separately accepted: product health | [verification](../../test/06_verification_test.go): `TestVerification_ClusterVersion`, `TestVerification_ClusterOperators`, `TestVerification_ClusterHealth` | OpenShift product/operator health exceeds existing CAPZ AKS/self-managed semantics. These internal functions also log several command failures without failing; copying them would not produce strong upstream assertions. | Define an explicit product contract before proposing coverage. Use typed API assertions and bounded convergence if accepted; retain broader OpenShift health tests here. |
| Out of scope: ROSA | Provider branches throughout this suite | ROSA uses CAPA/AWS. | Evaluate through the relevant provider project separately. |

## Implementation sequence and review gates

### 1. Confirm the provider contract before writing ARO tests

Compare the implementation branch with the reviewed upstream snapshot. Identify
any ARO provider PRs/branches and obtain maintainer agreement on API ownership,
resource readiness, supported authentication, region/service availability,
and whether test credentials can be supplied in public CI. Confirm whether
existing CAPZ maintainers or another project own the provider path.

Deliverable: a reviewed design/issue describing resource kinds, schemes,
template variables, ownership boundaries, infrastructure permissions, and
the CI operator responsible for cost and cleanup. If ARO support is still
unavailable, record the dependency and keep ARO tests internal; do not disguise
an AKS test as ARO coverage. This gate requires discussion, not an automatic
code contribution or new ticket created by this analysis.

### 2. Prepare the smallest runnable ARO fixture (P0)

Once gate 1 is met, add/register the ARO cluster template and only the needed
e2e configuration variables, intervals, schemes, and waiters. Generate template
outputs through upstream tooling. Supply credentials using the target harness's
established mechanism. Avoid fixed resource names or reliance on internal
installer scripts, credentials, endpoints, or MCE components.

Deliverable: a minimal ARO creation scenario using existing namespace/watch and
cleanup ownership. Verify it can diagnose and clean up partial provisioning.
Agree a unique focus expression and opt-in CI job before running cloud tests.

### 3. Establish lifecycle assertions (P0)

Implement smoke readiness, usable kubeconfig/Ready workers, and deletion
verification in that fixture. Use configured desired worker counts; ARO's
hosted control plane must not be counted as self-managed control-plane Nodes.
Use the [template](test-template.md) as a structural example and reuse CAPI
helpers when they already enforce the needed assertion.

Deliverable: one focused upstream test PR, or small dependent PRs when provider
and fixture changes need separate review. Demonstrate a successful lifecycle
and evidence for failure cleanup, including the owned-resource boundary.

### 4. Add justified provider-specific behavior (P1/P2)

Add diagnostics, ExternalAuth, and HCP settings only after their prerequisite
contracts/fixtures are accepted. Prefer helpers called from the existing ARO
scenario when lifecycle and credentials can be shared. Use separate opt-in
specs for incompatible or destructive failure setups. Tag preservation should
be a narrow regression PR only after identifying missing coverage.

Deliverable: each PR names a concrete coverage gap, deterministic assertions,
bounded intervals, cleanup owner, expected incremental cloud cost, and CI
selection. Do not add scaling/upgrade cases based solely on existing upstream
AKS coverage: first establish an ARO requirement and a source scenario.

### 5. Validate and hand off

Run upstream's required static/unit checks and the selected e2e spec, following
the [contribution process](README.md#contribution-and-review-process).
Confirm the exact test is selected by its assigned CI job and does not break
parallel isolation. Attach actual JUnit/log artifacts and report skipped or
unrun checks explicitly. A dry-run that lists a spec is discovery evidence,
not cluster-behavior verification.

For ARO-24157 review, verify the framework document, prioritized list, process,
and template are accepted and recheck child issues before closing the Epic.
For ARO-24156, start at gate 1 and turn accepted, unblocked steps into focused
implementation work. No ARO fixture, upstream PR, or cloud test result is
claimed by these documents.
