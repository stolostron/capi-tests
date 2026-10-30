package test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	upgradePollInterval = 15 * time.Second

	kindHcpCluster  = "HcpOpenShiftCluster"
	kindHcpNodePool = "HcpOpenShiftClustersNodePool"
)

var upgradeVersionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+(\.[0-9]+)?$`)

// AROUpgradeResource is an embedded ASO resource to upgrade, plus the full
// CAPI manifest (AROControlPlane or AROMachinePool) that carries it.
type AROUpgradeResource struct {
	Kind, Name, Namespace, Version string
	Manifest                       []byte
}

// parseUpgradeVersion parses "X.Y" or "X.Y.Z" into 2 or 3 integers.
func parseUpgradeVersion(v string) ([]int, error) {
	if !upgradeVersionPattern.MatchString(v) {
		return nil, fmt.Errorf("invalid OpenShift version %q: expected X.Y or X.Y.Z", v)
	}
	parts := strings.Split(v, ".")
	out := make([]int, len(parts))
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, fmt.Errorf("invalid OpenShift version %q: %w", v, err)
		}
		out[i] = n
	}
	return out, nil
}

// compareUpgradeVersions compares only the components both versions specify,
// so an X.Y version is equal to every X.Y.Z patch release.
func compareUpgradeVersions(a, b []int) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

// upgradeVersionMatches reports whether a version reported by the service
// satisfies target. An X.Y target accepts any X.Y.Z patch.
func upgradeVersionMatches(actual, target string) bool {
	return actual == target || (strings.Count(target, ".") == 1 && strings.HasPrefix(actual, target+"."))
}

// checkNoUpgradeDowngrade returns an error if target is older than current.
func checkNoUpgradeDowngrade(current, target string) error {
	cur, err := parseUpgradeVersion(current)
	if err != nil {
		return fmt.Errorf("current version: %w", err)
	}
	tgt, err := parseUpgradeVersion(target)
	if err != nil {
		return err
	}
	if compareUpgradeVersions(tgt, cur) < 0 {
		return fmt.Errorf("refusing downgrade from %s to %s", current, target)
	}
	return nil
}

// yamlPath walks mapping keys from n (a document or mapping node); nil if absent.
func yamlPath(n *yaml.Node, path ...string) *yaml.Node {
	if n != nil && n.Kind == yaml.DocumentNode && len(n.Content) > 0 {
		n = n.Content[0]
	}
	for _, key := range path {
		if n == nil || n.Kind != yaml.MappingNode {
			return nil
		}
		var next *yaml.Node
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == key {
				next = n.Content[i+1]
				break
			}
		}
		n = next
	}
	return n
}

func yamlString(n *yaml.Node, path ...string) string {
	if v := yamlPath(n, path...); v != nil {
		return v.Value
	}
	return ""
}

// embeddedResources returns the entries of doc's spec.resources that have the
// given kind and, if owner is set, spec.owner.name == owner.
func embeddedResources(doc *yaml.Node, kind, owner string) []*yaml.Node {
	list := yamlPath(doc, "spec", "resources")
	if list == nil || list.Kind != yaml.SequenceNode {
		return nil
	}
	var out []*yaml.Node
	for _, r := range list.Content {
		if yamlString(r, "kind") == kind && (owner == "" || yamlString(r, "spec", "owner", "name") == owner) {
			out = append(out, r)
		}
	}
	return out
}

// setEmbeddedVersion writes target into resource's spec.properties.version.id.
func setEmbeddedVersion(resource *yaml.Node, kind, namespace, target string) (AROUpgradeResource, error) {
	version := yamlPath(resource, "spec", "properties", "version", "id")
	if version == nil || version.Kind != yaml.ScalarNode {
		return AROUpgradeResource{}, fmt.Errorf("%s missing spec.properties.version.id", kind)
	}
	name := yamlString(resource, "metadata", "name")
	if name == "" {
		return AROUpgradeResource{}, fmt.Errorf("%s missing metadata.name", kind)
	}
	if ns := yamlString(resource, "metadata", "namespace"); ns != "" && ns != namespace {
		return AROUpgradeResource{}, fmt.Errorf("%s namespace %s does not match %s", name, ns, namespace)
	}
	if err := checkNoUpgradeDowngrade(version.Value, target); err != nil {
		return AROUpgradeResource{}, fmt.Errorf("%s %s: %w", kind, name, err)
	}
	version.Value = target
	version.Tag = "!!str"
	return AROUpgradeResource{Kind: kind, Name: name, Namespace: namespace, Version: target}, nil
}

func decodeYAMLDocuments(input []byte) ([]*yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(input))
	var docs []*yaml.Node
	for {
		var doc yaml.Node
		if err := dec.Decode(&doc); err == io.EOF {
			return docs, nil
		} else if err != nil {
			return nil, fmt.Errorf("decode YAML: %w", err)
		}
		docs = append(docs, &doc)
	}
}

// PrepareAROUpgrade sets the target versions in the generated manifests. It
// updates the selected AROControlPlane's HcpOpenShiftCluster and the node pools
// of every AROMachinePool owned by that cluster, and leaves everything else
// untouched. Nothing is returned on error. Resources are returned control
// plane first.
func PrepareAROUpgrade(input []byte, controlPlane, namespace, cpVersion, poolVersion string) ([]byte, []AROUpgradeResource, error) {
	cp, err := parseUpgradeVersion(cpVersion)
	if err != nil {
		return nil, nil, err
	}
	pool, err := parseUpgradeVersion(poolVersion)
	if err != nil {
		return nil, nil, err
	}
	if compareUpgradeVersions(pool, cp) > 0 {
		return nil, nil, fmt.Errorf("node pool target %s exceeds control plane target %s", poolVersion, cpVersion)
	}
	docs, err := decodeYAMLDocuments(input)
	if err != nil {
		return nil, nil, err
	}

	var cpDoc *yaml.Node
	for _, doc := range docs {
		if yamlString(doc, "kind") == "AROControlPlane" && yamlString(doc, "metadata", "name") == controlPlane && yamlString(doc, "metadata", "namespace") == namespace {
			if cpDoc != nil {
				return nil, nil, fmt.Errorf("duplicate AROControlPlane %s", controlPlane)
			}
			cpDoc = doc
		}
	}
	if cpDoc == nil {
		return nil, nil, fmt.Errorf("AROControlPlane %s not found in namespace %s", controlPlane, namespace)
	}

	clusters := embeddedResources(cpDoc, kindHcpCluster, "")
	if len(clusters) != 1 {
		return nil, nil, fmt.Errorf("expected exactly one %s in %s, found %d", kindHcpCluster, controlPlane, len(clusters))
	}
	cpRes, err := setEmbeddedVersion(clusters[0], kindHcpCluster, namespace, cpVersion)
	if err != nil {
		return nil, nil, err
	}
	refs := []AROUpgradeResource{cpRes}
	manifestDocs := []*yaml.Node{cpDoc}

	for _, doc := range docs {
		if yamlString(doc, "kind") != "AROMachinePool" || yamlString(doc, "metadata", "namespace") != namespace {
			continue
		}
		pools := embeddedResources(doc, kindHcpNodePool, cpRes.Name)
		if len(pools) == 0 {
			continue
		}
		if len(pools) != 1 {
			return nil, nil, fmt.Errorf("expected exactly one %s in AROMachinePool %s, found %d", kindHcpNodePool, yamlString(doc, "metadata", "name"), len(pools))
		}
		res, err := setEmbeddedVersion(pools[0], kindHcpNodePool, namespace, poolVersion)
		if err != nil {
			return nil, nil, err
		}
		refs = append(refs, res)
		manifestDocs = append(manifestDocs, doc)
	}
	if len(refs) < 2 {
		return nil, nil, fmt.Errorf("no node pools owned by %s", cpRes.Name)
	}

	for i, doc := range manifestDocs {
		if refs[i].Manifest, err = yaml.Marshal(doc); err != nil {
			return nil, nil, err
		}
	}
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	for _, doc := range docs {
		if err := enc.Encode(doc); err != nil {
			return nil, nil, err
		}
	}
	if err := enc.Close(); err != nil {
		return nil, nil, err
	}
	return out.Bytes(), refs, nil
}

// AROUpgradeResourceReady reports whether an ASO resource has reached target
// and is Ready for its current generation (not a stale Ready condition).
func AROUpgradeResourceReady(data []byte, target string) bool {
	var obj struct {
		Metadata struct{ Generation int64 }
		Spec     struct {
			Properties struct{ Version struct{ ID string } }
		}
		Status struct {
			Properties struct{ Version struct{ ID string } }
			Conditions []struct {
				Type, Status       string
				ObservedGeneration int64
			}
		}
	}
	if json.Unmarshal(data, &obj) != nil || obj.Metadata.Generation < 1 ||
		obj.Spec.Properties.Version.ID != target || !upgradeVersionMatches(obj.Status.Properties.Version.ID, target) {
		return false
	}
	for _, c := range obj.Status.Conditions {
		if c.Type == "Ready" {
			return c.Status == "True" && c.ObservedGeneration == obj.Metadata.Generation
		}
	}
	return false
}

// AROUpgradeClusterVersionReady reports whether the workload ClusterVersion's
// newest rollout reached target and completed healthily.
func AROUpgradeClusterVersionReady(data []byte, target string) bool {
	var obj struct {
		Status struct {
			Desired    struct{ Version string }
			History    []struct{ Version, State string }
			Conditions []struct{ Type, Status string }
		}
	}
	if json.Unmarshal(data, &obj) != nil {
		return false
	}
	s := obj.Status
	if !upgradeVersionMatches(s.Desired.Version, target) || len(s.History) == 0 ||
		s.History[0].State != "Completed" || !upgradeVersionMatches(s.History[0].Version, target) {
		return false
	}
	conditions := map[string]string{}
	for _, c := range s.Conditions {
		conditions[c.Type] = c.Status
	}
	return conditions["Available"] == "True" && conditions["Progressing"] == "False" && conditions["Failing"] == "False"
}

// ValidateAROUpgradeLiveVersion refuses to downgrade a live resource that was
// upgraded by someone else since aro.yaml was generated.
func ValidateAROUpgradeLiveVersion(data []byte, target string) error {
	var obj struct {
		Spec struct {
			Properties struct{ Version struct{ ID string } }
		}
	}
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("decode live resource: %w", err)
	}
	return checkNoUpgradeDowngrade(obj.Spec.Properties.Version.ID, target)
}

// WaitForAROUpgrade polls check until it succeeds or ctx ends, and reports the
// last check error on timeout.
func WaitForAROUpgrade(ctx context.Context, interval time.Duration, check func() error) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var last error
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("upgrade did not converge: %w (last check: %v)", err, last)
		}
		if last = check(); last == nil {
			return nil
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

// RunUpgradeCommand runs kubectl bounded by ctx, including credential plugins.
func RunUpgradeCommand(ctx context.Context, stdin []byte, args ...string) (string, error) {
	// #nosec G204 -- binary is fixed; args are built from validated config and resource names from the generated manifests
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	cmd.WaitDelay = time.Second
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	output, err := cmd.CombinedOutput()
	if err != nil {
		return string(output), fmt.Errorf("kubectl %s failed: %w: %s", strings.Join(args, " "), err, output)
	}
	return string(output), nil
}

// ReconcileAROUpgrade checks every resource against the live cluster, saves the
// requested versions, then applies and waits for the control plane (including
// the workload ClusterVersion) before touching any node pool. run and save are
// injected so ordering can be tested without a cluster.
func ReconcileAROUpgrade(ctx context.Context, resources []AROUpgradeResource, managementArgs []string, workloadConfig string, interval time.Duration,
	run func(context.Context, []byte, ...string) (string, error), save func() error) error {
	if len(resources) < 2 || resources[0].Kind != kindHcpCluster {
		return fmt.Errorf("upgrade requires a control plane followed by node pools")
	}
	kubectl := func(stdin []byte, args ...string) (string, error) {
		return run(ctx, stdin, append(append([]string{}, managementArgs...), args...)...)
	}
	get := func(r AROUpgradeResource) (string, error) {
		return kubectl(nil, "get", r.Kind+".redhatopenshift.azure.com", r.Name, "-o", "json")
	}

	for _, r := range resources {
		output, err := get(r)
		if err != nil {
			return fmt.Errorf("upgrade prerequisite: %w", err)
		}
		if err := ValidateAROUpgradeLiveVersion([]byte(output), r.Version); err != nil {
			return fmt.Errorf("%s/%s: %w", r.Kind, r.Name, err)
		}
	}
	if err := save(); err != nil {
		return fmt.Errorf("save upgrade versions: %w", err)
	}

	for i, r := range resources {
		if _, err := kubectl(r.Manifest, "apply", "-f", "-"); err != nil {
			return fmt.Errorf("apply upgrade %s/%s: %w", r.Kind, r.Name, err)
		}
		err := WaitForAROUpgrade(ctx, interval, func() error {
			output, err := get(r)
			if err != nil {
				return err
			}
			if !AROUpgradeResourceReady([]byte(output), r.Version) {
				return fmt.Errorf("%s/%s awaiting version %s and current Ready condition", r.Kind, r.Name, r.Version)
			}
			if i > 0 {
				return nil
			}
			output, err = run(ctx, nil, "--kubeconfig", workloadConfig, "--request-timeout=30s", "get", "clusterversion.config.openshift.io", "version", "-o", "json")
			if err != nil {
				return err
			}
			if !AROUpgradeClusterVersionReady([]byte(output), r.Version) {
				return fmt.Errorf("workload ClusterVersion has not completed %s", r.Version)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("%s/%s: %w", r.Kind, r.Name, err)
		}
	}
	return nil
}
