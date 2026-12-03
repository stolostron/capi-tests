# Manual CRD removal test decision

Decision for [ARO-24406](https://redhat.atlassian.net/browse/ARO-24406).
Evidence reviewed: 2026-10-30. This records a test policy; it does not
implement or execute CRD deletion.

## Decision

Keep manual CRD removal out of the normal workload lifecycle and cleanup
phases. A separate, explicitly selected uninstall/cleanup/reinstall scenario on
a disposable OpenShift hub is the right way to test it, but it is **deferred
and currently unscheduled** (see [Follow-up](#follow-up)).

Routine workload deletion should let the installed controllers reconcile the
workload's resources. In external MCE mode, retain the management installation
and restore component settings changed by the run, as
[`TestTeardown_RevertMCEComponents`](../test/09_teardown_test.go) does. A
remaining management CRD alone is not a failed workload cleanup assertion.
Investigate remaining workload CRs and cloud resources separately; deleting
their API definitions is not evidence that their infrastructure was cleaned up.

## Evidence

The [ACM 2.14 uninstall guide](https://docs.redhat.com/en/documentation/red_hat_advanced_cluster_management_for_kubernetes/2.14/html-single/install/index#uninstalling)
distinguishes removing the MultiClusterHub instance from uninstalling the
operator, and says a complete operator uninstall can leave CRDs. Its
prerequisites include detaching managed clusters other than the self-managed
hub and removing enabled services as applicable.

The [ACM 2.14 artifact cleanup guide](https://docs.redhat.com/en/documentation/red_hat_advanced_cluster_management_for_kubernetes/2.14/html-single/install/index#cleanup-artifacts)
covers reinstalling on a previously used hub and contains explicit CRD and
artifact removals. Its published list contains ACM CRDs; it does not establish
a CAPZ CRD inventory, and this decision does not infer a CAPZ removal procedure
from it. [ARO-24405](https://redhat.atlassian.net/browse/ARO-24405) asked for
that CAPZ guidance and was closed as "Won't do".

## Isolated scenario (design only)

1. Use a dedicated disposable hub with an explicit kubeconfig; reject shared or
   unidentified hubs. Record ACM/MCE/CAPZ versions and the documentation
   revision used.
2. Complete the workload lifecycle first, meet the product uninstall
   prerequisites, and abort on remaining dependents. Inventory the exact CRDs
   and custom resources named by the version-specific procedure, and save that
   evidence before any destructive step.
3. Follow the documented uninstall sequence with explicit authorization for
   the destructive steps (CRDs are cluster-scoped, so a namespace is not an
   isolation boundary). Record residual CRDs before any manual cleanup, so
   operator behavior is distinguished from manual intervention.
4. Delete only the approved explicit list: no wildcard discovery, no finalizer
   removal. Stop on unexpected CRs, unknown ownership, stuck deletion or
   authorization failures, and keep diagnostics.
5. Verify absence with successful API queries (permission, connection and
   discovery errors are failures, not absence), then reinstall the supported
   version and require operator readiness, recreated CRDs and a minimal CAPZ
   workload create/verify/delete cycle.

A cheaper first stage is to disable and re-enable only the CAPZ MCE component
(`cluster-api-provider-azure-preview`) on the disposable hub, as the suite
already does with `MCE_AUTO_ENABLE`, and inventory which CRDs remain. It does
not cover the ACM artifact cleanup guide, so it is not a substitute.

## Alternatives

- **CRD deletion in phases 07–09:** rejected. It couples workload cleanup to
  management platform destruction and makes reuse of an external hub unsafe.
- **Read-only residue check:** cannot prove that manual removal and reinstall
  work, but needs no deletion and can be used now after workload cleanup. The
  ARO-24405 discussion proposed this check (verify the kinds against the
  installed CRDs first, the list may be stale):

  ```bash
  oc get -A AROCluster,AROControlPlane,AROMachinePool,Cluster,HcpOpenShiftCluster,HcpOpenShiftClustersExternalAuth,HcpOpenShiftClustersNodePool,MachinePool,NetworkSecurityGroup,ResourceGroup,RoleAssignment,UserAssignedIdentity,Vault,VirtualNetwork,VirtualNetworksSubnet
  ```

  "No resources found" means no workload CRs remain; it says nothing about
  CRDs. Wiring it into phase 08 is a separate decision.

## Follow-up

No new environment flag, Make target, CI job or deletion helper is introduced.
The scenario stays deferred because its prerequisite, a reviewed CAPZ CRD
removal procedure, is not planned (ARO-24405 closed). Reconsider it if any of
these happens: ACM/CAPZ publishes a version-specific CRD removal procedure, a
disposable-hub owner and supported version combination are assigned, or a
reported orphaned-CRD problem needs reproduction. Then open a new
implementation item that references this document. Live deletion and reinstall
validation have not been performed.
