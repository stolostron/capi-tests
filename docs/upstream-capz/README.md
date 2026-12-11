# Upstream CAPZ e2e analysis and contribution strategy

This analysis supports [ARO-24157](https://redhat.atlassian.net/browse/ARO-24157).
It provides the framework review, scenario selection, contribution process,
and a starting point for implementation under
[ARO-24156](https://redhat.atlassian.net/browse/ARO-24156).

- [Prioritized scenarios and implementation plan](contribution-plan.md)
- [New e2e test template](test-template.md)

## Evidence and scope

Reviewed on 2026-12-11 against upstream CAPZ commit
[`97533e36b1f6dc9448c619a5b3321e266b1260d0`](https://github.com/kubernetes-sigs/cluster-api-provider-azure/tree/97533e36b1f6dc9448c619a5b3321e266b1260d0)
and this suite at `d0b42d42a11cb6f41cb7f152ec312b0c872eabf0`.
The upstream references below are pinned so the findings remain reproducible.
Recheck them against the intended implementation branch before contributing.

This is source analysis: no upstream build, cluster deployment, or cloud e2e
run was performed to establish runtime behavior. The Jira child-issue search
(`parent = ARO-24157`) returned no issues at review time. The Epic's definition
of done still needs to be checked at closeout; preparing these documents does
not close either Epic or create implementation tickets.

## Recommendation and compatibility boundary

Contribute focused assertions through the existing CAPZ harness, extending
existing lifecycle specs where possible. Keep installation and product
integration tests here. Upstream already tests cluster creation, managed node
pools, tags, upgrades, and deletion; porting our numbered phases wholesale
would duplicate coverage and introduce installer dependencies.

The reviewed upstream `api/`, `config/`, and `test/e2e/` trees contain no
ARO/OpenShift-specific provider APIs or e2e scenarios. Its managed Kubernetes
paths cover AKS, including ASO-backed AKS. ASO-backed AKS is not evidence of
ARO support. AROControlPlane, AROMachinePool, ExternalAuth, and HCP diagnostic
setting assertions therefore depend on an agreed upstream provider/API path,
fixtures, credentials, and CI ownership before they can become runnable CAPZ
tests. This analysis does not establish whether a downstream or unmerged
branch already supplies that support.

## Framework map

All upstream paths in this table refer to the pinned CAPZ revision.

| Area | Source | Role and implications |
|------|--------|-----------------------|
| Suite entry | [e2e_suite_test.go](https://github.com/kubernetes-sigs/cluster-api-provider-azure/blob/97533e36b1f6dc9448c619a5b3321e266b1260d0/test/e2e/e2e_suite_test.go) | `TestE2E` registers Gomega's failure handler and runs the Ginkgo v2 suite `capz-e2e`; files use the `e2e` build tag. |
| Shared setup | Same suite file | `SynchronizedBeforeSuite` loads configuration, creates a local clusterctl repository, obtains a bootstrap cluster, initializes providers, and shares configuration/kubeconfig across parallel processes. `SynchronizedAfterSuite` disposes shared resources unless cleanup is skipped. |
| Lifecycle scenarios | [azure_test.go](https://github.com/kubernetes-sigs/cluster-api-provider-azure/blob/97533e36b1f6dc9448c619a5b3321e266b1260d0/test/e2e/azure_test.go) | `Describe` / `Context` / `It` compose workload creation scenarios. `BeforeEach` prepares an isolated namespace, watches, result object, and ASO credentials. `AfterEach` collects artifacts and cleans up. |
| Shared CAPI scenarios | [capi_test.go](https://github.com/kubernetes-sigs/cluster-api-provider-azure/blob/97533e36b1f6dc9448c619a5b3321e266b1260d0/test/e2e/capi_test.go) | Reuses CAPI e2e scenarios; inspect these before adding another generic lifecycle or upgrade test. |
| Feature assertions | [aks_node_labels.go](https://github.com/kubernetes-sigs/cluster-api-provider-azure/blob/97533e36b1f6dc9448c619a5b3321e266b1260d0/test/e2e/aks_node_labels.go), [aks_tags.go](https://github.com/kubernetes-sigs/cluster-api-provider-azure/blob/97533e36b1f6dc9448c619a5b3321e266b1260d0/test/e2e/aks_tags.go) | Reusable `XSpec(ctx, inputGetter)` helpers with typed `XSpecInput`, bounded `Eventually` polling, and assertions against Kubernetes and Azure state. |
| Lifecycle helpers | [common.go](https://github.com/kubernetes-sigs/cluster-api-provider-azure/blob/97533e36b1f6dc9448c619a5b3321e266b1260d0/test/e2e/common.go) | Namespace/event setup, functional options for cluster template application, artifact dumping, cluster deletion, namespace deletion, and resource-group absence checks. |
| Cluster access | [azure_clusterproxy.go](https://github.com/kubernetes-sigs/cluster-api-provider-azure/blob/97533e36b1f6dc9448c619a5b3321e266b1260d0/test/e2e/azure_clusterproxy.go) | Wraps CAPI's `framework.ClusterProxy`, registers schemes, and collects workload node, pod, and Azure activity logs. |
| Configuration | [azure-dev.yaml](https://github.com/kubernetes-sigs/cluster-api-provider-azure/blob/97533e36b1f6dc9448c619a5b3321e266b1260d0/test/e2e/config/azure-dev.yaml) | Defines provider versions, images, variables, cluster-template mappings, and named timeout/poll intervals. |
| Cluster templates | [templates/test/ci](https://github.com/kubernetes-sigs/cluster-api-provider-azure/tree/97533e36b1f6dc9448c619a5b3321e266b1260d0/templates/test/ci) | Kustomize sources and rendered flavors such as `aks` and `aks-aso`; register new flavors through the e2e configuration. |
| Runner and output | [e2e.mk](https://github.com/kubernetes-sigs/cluster-api-provider-azure/blob/97533e36b1f6dc9448c619a5b3321e266b1260d0/e2e.mk), [ci-e2e.sh](https://github.com/kubernetes-sigs/cluster-api-provider-azure/blob/97533e36b1f6dc9448c619a5b3321e266b1260d0/scripts/ci-e2e.sh) | Builds/loads or pushes controller images, prepares bootstrap infrastructure, substitutes config variables, and invokes Ginkgo with reports/artifact paths. |

At this revision `go.mod` declares Go 1.26.0, toolchain 1.26.10, Ginkgo
v2.35.0, Gomega v1.44.0, and ASO v2.22.0. Use the target branch's versions;
these are observations, not new dependencies for this repository.

## Expected test structure

1. Add the assertion to the closest existing lifecycle `It` if it can reuse
   the same cluster. Introduce a separate scenario only for an incompatible
   topology, identity, or failure setup.
2. Put reusable behavior in `test/e2e/<feature>.go` in package `e2e`, with
   `//go:build e2e`, the upstream license header, a typed input struct, and
   a `FeatureSpec(ctx, inputGetter)` function. `_test.go` files register suites
   and scenarios; feature helpers need not have that suffix.
3. Validate inputs with `Expect`. Use `By` / `Byf` for steps and `Logf` for
   diagnostics. Access management/workload clusters through cluster proxies
   and typed clients. Use Azure SDK clients for Azure-side assertions.
4. Use `e2eConfig.GetIntervals(specName, key)` for timeout/poll settings and
   `Eventually` for asynchronous state. Assert the intended state, including
   node readiness or resource absence, rather than treating printed output
   or an unavailable API as success.
5. Reuse the enclosing lifecycle's namespace, watches, and cleanup. Collect
   diagnostics before deleting resources. Handle partially created clusters
   and restore mutations when reusing a fixture. Do not add a second cleanup
   owner for resources already managed by `dumpSpecResourcesAndCleanup`.

Unlike this repository's Make-orchestrated phases, upstream specs can execute
in parallel. Specs must not require another spec to run first or rely on
local phase output. Names, resource groups, namespaces, and artifacts must
remain isolated between parallel processes.

## Execution and output contract

The upstream Makefile defaults `GINKGO_FOCUS` to `\[REQUIRED\]`,
`GINKGO_NODES` to 3, and `ARTIFACTS` to `<repo>/_artifacts`.
`scripts/ci-e2e.sh` explicitly exports `GINKGO_NODES=10`; setting it in the
environment before invoking that script does not reduce that value.
`[REQUIRED]` and `[Managed Kubernetes]` in existing scenario descriptions
are text matched by focus expressions, not necessarily Ginkgo `Label` values.
Adding a description marker alone does not arrange CI coverage.

`e2e.mk` runs Ginkgo with `-v --trace --timeout=4h --tags=e2e`, configured
focus/skip expressions, process count, and:

```text
--output-dir=<ARTIFACTS>
--junit-report=junit.e2e_suite.1.xml
-e2e.artifacts-folder=<ARTIFACTS>
-e2e.config=<substituted configuration>
```

Expected outputs are:

| Output | Meaning |
|--------|---------|
| Ginkgo console stream | Suite/spec names, `By` steps, assertions with source locations, durations, and passed/failed/skipped summary. Exact formatting and counts depend on the run. |
| `Logf` messages | Timestamped `INFO` diagnostics written to `GinkgoWriter`. No custom capi-tests banner or parser is required. |
| `<ARTIFACTS>/junit.e2e_suite.1.xml` | Machine-readable Ginkgo JUnit results used to determine actual executed and failed specs. |
| `<ARTIFACTS>/repository/` | Suite-generated local clusterctl repository. |
| `<ARTIFACTS>/clusters/<bootstrap-name>/` | Controller/event logs and dumped CAPI resources (`resources/`) collected by the harness. |
| `<ARTIFACTS>/clusters/<workload-name>/` | Workload logs and Azure diagnostics when collection is enabled and the cluster exists. |

An illustrative console sequence is `Workload cluster creation` → selected
context and `It` → `STEP: ...` → assertion result → suite summary. This is
not captured output from a successful run. A focused run is useful evidence
only when it selects and executes the intended spec; zero specs or skipped
specs do not validate the new behavior.

Cleanup normally dumps CAPI objects, collects workload logs, deletes clusters
and namespace, invokes additional cleanup, and checks the configured resource
group is absent. `SKIP_CLEANUP` and `SKIP_LOG_COLLECTION` change that behavior.
The resource-group check is not a subscription-wide orphan scan, and tests
must distinguish owned resources from shared or externally supplied ones.

## Contribution and review process

The source of truth is upstream
[CONTRIBUTING.md](https://github.com/kubernetes-sigs/cluster-api-provider-azure/blob/97533e36b1f6dc9448c619a5b3321e266b1260d0/CONTRIBUTING.md),
the [development guide](https://github.com/kubernetes-sigs/cluster-api-provider-azure/blob/97533e36b1f6dc9448c619a5b3321e266b1260d0/docs/book/src/developers/development.md),
[OWNERS](https://github.com/kubernetes-sigs/cluster-api-provider-azure/blob/97533e36b1f6dc9448c619a5b3321e266b1260d0/OWNERS),
and the [PR template](https://github.com/kubernetes-sigs/cluster-api-provider-azure/blob/97533e36b1f6dc9448c619a5b3321e266b1260d0/.github/pull_request_template.md).

1. Agree the specific coverage gap, provider path, and cost with maintainers
   before implementing a new ARO fixture or CI job. Confirm Kubernetes CLA
   coverage for all contributed code.
2. Work in a fork/feature branch from the target upstream branch. Keep each
   PR focused; reference a public upstream issue when one exists. Keep
   internal Jira context in this repository's tracking rather than making
   public reviewers depend on a restricted ticket.
3. Adapt the helper/template and add its invocation to an existing spec.
   Add config, template sources/generated output, and docs only as needed.
   Follow upstream generation commands rather than editing generated YAML
   alone. Recheck overlap against current tests before creating a new spec.
4. Run the target branch's `make lint`, `make verify`, and `make test`, as
   described in its development guide. Then run a focused cloud e2e scenario
   in an authorized environment, with its existing runner and prerequisites.
   Record commit, focus/skip expressions, executed spec count, region,
   duration, JUnit path, artifacts, cleanup outcome, and any failures.
5. Fill in upstream's PR template: kind, behavior/reason, related public
   issues, reviewer notes, TODOs, and release note (`NONE` when appropriate).
   `/kind feature` is appropriate for new test coverage; use the kind matching
   the actual change for bug fixes or flakes. Use meaningful, squashed commits
   and the required `Assisted-by:` attribution for AI-assisted changes.
6. Obtain review from the relevant OWNERS reviewers and approval from an
   authorized approver. The contribution guide explicitly requires at least
   one maintainer LGTM. Confirm current Prow approval/merge gates and required
   checks on the actual PR; a local pass alone is insufficient.

The pinned [jobs guide](https://github.com/kubernetes-sigs/cluster-api-provider-azure/blob/97533e36b1f6dc9448c619a5b3321e266b1260d0/docs/book/src/developers/jobs.md)
documents required build/test/verify and selected e2e jobs. Its standard Azure
e2e focus excludes AKS while an experimental job selects AKS. Validate the
current job configuration in `kubernetes/test-infra` before assigning a new
scenario to CI; the guide does not prove that an ARO scenario will run.

For this analysis, the proposed documentation PR target is
`stolostron/capi-tests`. Future runnable CAPZ test contributions target
`kubernetes-sigs/cluster-api-provider-azure`; CI job changes may require a
separate `kubernetes/test-infra` PR. Creating those PRs, posting comments, or
changing Jira links/status requires the applicable explicit authorization.
