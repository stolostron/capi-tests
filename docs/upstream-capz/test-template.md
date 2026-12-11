# Template for a CAPZ e2e assertion

Use this alongside the [framework analysis](README.md) and
[contribution plan](contribution-plan.md). It illustrates the upstream
`FeatureSpec(ctx, inputGetter)` pattern using typed workload Node assertions.
It is documentation, not a registered test or an implementation of ARO support.
Check for an existing CAPI helper before adding this code upstream.

## Feature helper

Suggested destination in an upstream implementation branch:
`test/e2e/workload_nodes.go`. Keep the target branch's build tags/license header,
package, dependency versions, and naming conventions. This example validates
all Nodes; use an explicit selector and corresponding expected count when the
scenario requires only a particular worker pool.

```go
//go:build e2e
// +build e2e

/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package e2e

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/cluster-api/test/framework"
)

type WorkloadNodesSpecInput struct {
	WorkloadCluster   framework.ClusterProxy
	ExpectedNodeCount int
	WaitIntervals     []interface{}
}

func WorkloadNodesSpec(ctx context.Context, inputGetter func() WorkloadNodesSpecInput) {
	Expect(ctx).NotTo(BeNil())
	Expect(inputGetter).NotTo(BeNil())
	input := inputGetter()
	Expect(input.WorkloadCluster).NotTo(BeNil())
	Expect(input.ExpectedNodeCount).To(BeNumerically(">", 0))
	Expect(input.WaitIntervals).To(HaveLen(2), "provide timeout and polling interval")
	workloadClient := input.WorkloadCluster.GetClient()
	Expect(workloadClient).NotTo(BeNil())

	By("Waiting for the expected workload Nodes to be Ready")
	Eventually(func(g Gomega) {
		nodes := &corev1.NodeList{}
		g.Expect(workloadClient.List(ctx, nodes)).To(Succeed())
		g.Expect(nodes.Items).To(HaveLen(input.ExpectedNodeCount))
		for _, node := range nodes.Items {
			g.Expect(node.DeletionTimestamp).To(BeNil(), "node %s is terminating", node.Name)
			g.Expect(node.Status.Conditions).To(ContainElement(And(
				HaveField("Type", corev1.NodeReady),
				HaveField("Status", corev1.ConditionTrue),
			)), "node %s must be Ready", node.Name)
		}
	}, input.WaitIntervals...).Should(Succeed())
	Logf("Observed %d Ready workload Nodes", input.ExpectedNodeCount)
}
```

## Scenario integration

Inside an existing lifecycle `It`, after template application and the appropriate
provider waiters, call the helper with the already created workload proxy.
Resolve the desired count from that scenario's configuration/topology; count
self-managed control-plane Nodes only when they exist in the workload cluster.

```go
By("Verifying workload Node readiness", func() {
	WorkloadNodesSpec(ctx, func() WorkloadNodesSpecInput {
		return WorkloadNodesSpecInput{
			WorkloadCluster: bootstrapClusterProxy.GetWorkloadCluster(
				ctx, namespace.Name, clusterName),
			ExpectedNodeCount: expectedNodeCount,
			WaitIntervals:     e2eConfig.GetIntervals(specName, "wait-nodes-ready"),
		}
	})
})
```

`ctx`, `namespace`, `clusterName`, `specName`, `bootstrapClusterProxy`, and
`expectedNodeCount` must be supplied by the enclosing scenario. The pinned
configuration already defines `default/wait-nodes-ready`. Keep the existing
`BeforeEach` / `AfterEach` namespace, event watches, artifact collection, and
cleanup. Do not register a new top-level spec that assumes this cluster was
created by a previous spec.

For a new topology, first adapt an existing `azure_test.go` lifecycle context,
including its credentials and partial-failure cleanup, and add the appropriate
template registration and provider waiters. The generic default kubeadm
waiters must not be assumed to work for an ARO hosted control plane.

## Verification when turning the template into code

1. Format and compile the helper against the target upstream branch; a Go
   parser or `gofmt` check alone does not validate dependency APIs.
2. Run the target branch's static/unit checks. Check Ginkgo discovery against
   the full intended scenario text; do not run a filter for a helper name,
   since helpers are not registered specs.
3. In an authorized cloud test environment, execute the focused lifecycle and
   inspect JUnit for the actual spec count, failures, and skips. Record the
   focus/skip expressions, revision, region, and artifact location.
4. Confirm timeout diagnostics expose the count/Ready condition mismatch and
   that the existing teardown collects evidence and removes owned resources.

This template has no credentials, provisioning command, or independent cleanup
operation. Runnable cloud validation belongs to its eventual implementation PR.
