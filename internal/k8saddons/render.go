// Package k8saddons renders FastFarm's curated Kubernetes add-on manifest
// bundle (docs/PLANS/kubernetes-gpu-operators.md Slice B).
//
// The renderer is pure and deterministic: the same enabled add-on config and
// the same airgap environment always produce the same multi-document YAML and
// the same SHA-256 digest. The control-plane k8s-agent uses the digest as an
// ETag to reconcile /var/lib/rancher/k3s/server/manifests/fastfarm-addons.yaml
// (D1); k3s's built-in helm-controller then installs the HelmChart releases.
package k8saddons

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/svyourmom/fastfarm/internal/core"
)

// Pinned chart catalog. Versions were verified against the live Helm chart
// indexes on 2026-12-17; bump them deliberately (and re-verify the values
// schema) when upgrading (D2).
const (
	// NvidiaRepo/NvidiaChart/NvidiaVersion pin the NVIDIA GPU Operator
	// (CUDA) chart.
	NvidiaRepo    = "https://helm.ngc.nvidia.com/nvidia"
	NvidiaChart   = "gpu-operator"
	NvidiaVersion = "v26.7.3"

	// AMDRepo/AMDChart/AMDVersion pin the AMD GPU Operator (ROCm) chart.
	// The chart is published under the name "gpu-operator-charts" in the
	// rocm.github.io/gpu-operator index.
	AMDRepo    = "https://rocm.github.io/gpu-operator"
	AMDChart   = "gpu-operator-charts"
	AMDVersion = "v1.5.1"

	// CertManagerRepo/CertManagerChart/CertManagerVersion pin the
	// cert-manager prerequisite that is auto-rendered whenever the AMD
	// operator is enabled (D2: the AMD webhooks crashloop without it).
	CertManagerRepo    = "https://charts.jetstack.io"
	CertManagerChart   = "cert-manager"
	CertManagerVersion = "v1.22.0"
)

// HelmChart release names. The CP k8s-agent's status probes (Track C) match
// these exactly; changing one here requires changing the agent in lockstep.
const (
	NvidiaRelease   = "fastfarm-nvidia-gpu-operator"
	AMDRelease      = "fastfarm-amd-gpu-operator"
	CertManagerRele = "fastfarm-cert-manager"
)

// ManifestFileName is the file name the CP k8s-agent reconciles under the
// k3s server manifests directory (default
// /var/lib/rancher/k3s/server/manifests).
const ManifestFileName = "fastfarm-addons.yaml"

// helmChartNamespace is where k3s's helm-controller watches HelmChart CRs.
// Each chart installs its own workloads into its standard targetNamespace
// with createNamespace: true (never into kube-system, and never embedding a
// Namespace/kube-system object that k3s's deploy controller would try to
// prune when fastfarm-addons.yaml is deleted).
const (
	helmChartNamespace   = "kube-system"
	NvidiaNamespace      = "gpu-operator"
	AMDNamespace         = "kube-amd-gpu"
	CertManagerNamespace = "cert-manager"
)

// Airgap mirror overrides (Track A): non-empty values replace the pinned
// public repo URLs, e.g. for a private Harbor/Artifactory mirror.
const (
	envNvidiaRepo     = "FF_HELM_NVIDIA_REPO"
	envAMDRepo        = "FF_HELM_AMD_REPO"
	envCertManagerRep = "FF_HELM_CERTMANAGER_REPO"
)

// k3s containerd wiring for the operator-managed NVIDIA toolkit (D2): k3s
// keeps its containerd config under /var/lib/rancher/k3s and the toolkit must
// patch THAT config, not /etc/containerd — the #1 real-world k3s GPU pitfall.
// Preinstalled-driver images bake the toolkit in and configure k3s directly,
// so they must not run the toolkit daemonset (which would reload containerd).
var nvidiaToolkitEnv = []any{
	map[string]any{"name": "CONTAINERD_CONFIG", "value": "/var/lib/rancher/k3s/agent/etc/containerd/config.toml"},
	map[string]any{"name": "CONTAINERD_SOCKET", "value": "/run/k3s/containerd/containerd.sock"},
	map[string]any{"name": "CONTAINERD_RUNTIME_CLASS", "value": "nvidia"},
	map[string]any{"name": "CONTAINERD_SET_AS_DEFAULT", "value": "true"},
}

// Render turns the add-on configs of one cluster into the multi-document
// k3s manifest bundle plus its SHA-256 hex digest.
//
// Empty (or all-disabled) input renders the empty string with the empty
// digest: the API answers 204 and the agent removes fastfarm-addons.yaml so
// k3s's helm-controller cleanly uninstalls the releases (Track A/C).
//
// Errors are returned for enabled rows the renderer cannot honor: unknown
// add-on IDs or driver modes outside the add-on's ValidFor set. The store
// validates on write, so this is a fail-loud backstop, not a normal path.
func Render(addons []core.ClusterAddon) (manifest string, digest string, err error) {
	enabled := make(map[core.ClusterAddonID]core.ClusterAddon, len(addons))
	for _, a := range addons {
		if !a.AddonID.Valid() {
			return "", "", fmt.Errorf("k8saddons: render: unknown add-on ID %q", a.AddonID)
		}
		if a.Enabled {
			enabled[a.AddonID] = a
		}
	}
	if len(enabled) == 0 {
		return "", "", nil
	}

	var docs []map[string]any
	// Canonical catalog order (core.AllClusterAddonIDs); the AMD section
	// renders its cert-manager prerequisite first (D2).
	for _, id := range core.AllClusterAddonIDs {
		a, ok := enabled[id]
		if !ok {
			continue
		}
		switch id {
		case core.AddonNvidiaGPU:
			doc, err := nvidiaDoc(a)
			if err != nil {
				return "", "", err
			}
			docs = append(docs, doc)
		case core.AddonAMDGPU:
			amd, err := amdDocs(a)
			if err != nil {
				return "", "", err
			}
			docs = append(docs, amd...)
		}
	}

	var sb strings.Builder
	for _, doc := range docs {
		if err := encodeDoc(&sb, doc); err != nil {
			return "", "", err
		}
		sb.WriteString("---\n")
	}
	manifest = strings.TrimSuffix(sb.String(), "---\n")
	sum := sha256.Sum256([]byte(manifest))
	return manifest, hex.EncodeToString(sum[:]), nil
}

// helmChartDoc builds one helm.cattle.io/v1 HelmChart document. The CR lives
// in kube-system (where k3s's helm-controller watches it), while workloads
// install into targetNS with createNamespace: true.
func helmChartDoc(release, targetNS, repo, chart, version, valuesYAML string) map[string]any {
	spec := map[string]any{
		"repo":            repo,
		"chart":           chart,
		"version":         version,
		"targetNamespace": targetNS,
		"createNamespace": true,
	}
	if valuesYAML != "" {
		spec["valuesContent"] = valuesYAML
	}
	return map[string]any{
		"apiVersion": "helm.cattle.io/v1",
		"kind":       "HelmChart",
		"metadata": map[string]any{
			"name":      release,
			"namespace": helmChartNamespace,
		},
		"spec": spec,
	}
}

// encodeDoc writes one document deterministically: yaml.Marshal sorts map
// keys, so identical inputs always produce identical bytes (and digest).
func encodeDoc(sb *strings.Builder, doc map[string]any) error {
	b, err := yaml.Marshal(doc)
	if err != nil {
		return fmt.Errorf("k8saddons: render: marshal: %w", err)
	}
	sb.Write(b)
	return nil
}

// repoOrEnv returns the pinned repo URL unless the airgap mirror env var
// (D2/risks table) is set to a non-empty value, in which case the mirror wins.
func repoOrEnv(pinned, envName string) string {
	if v := strings.TrimSpace(os.Getenv(envName)); v != "" {
		return v
	}
	return pinned
}

// chartVersionOrPinned honors an explicit per-row chart_version override;
// empty means the renderer's pinned catalog default (D2).
func chartVersionOrPinned(override, pinned string) string {
	if v := strings.TrimSpace(override); v != "" {
		return v
	}
	return pinned
}

// nvidiaDoc renders the NVIDIA HelmChart with driver-mode defaults (D3),
// plus any user values deep-merged on top (risk: user override must not wipe
// toolkit.env). Operator-managed mode retains the k3s containerd wiring (D2).
// Preinstalled-driver images already contain the toolkit and let k3s detect
// its runtime at startup; running the toolkit daemonset there would patch and
// reload containerd after k3s has started.
func nvidiaDoc(a core.ClusterAddon) (map[string]any, error) {
	if !a.DriverMode.ValidFor(core.AddonNvidiaGPU) {
		return nil, fmt.Errorf("k8saddons: nvidia: driver mode %q not valid for %s", a.DriverMode, core.AddonNvidiaGPU)
	}
	operatorManaged := a.DriverMode == core.DriverModeOperator
	toolkit := map[string]any{
		"enabled": operatorManaged,
	}
	if operatorManaged {
		toolkit["env"] = nvidiaToolkitEnv
	}
	defaults := map[string]any{
		"driver": map[string]any{
			"enabled": operatorManaged,
		},
		"toolkit": toolkit,
	}
	values, err := renderValues(defaults, a.ValuesYAML)
	if err != nil {
		return nil, fmt.Errorf("k8saddons: nvidia: %w", err)
	}
	repo := repoOrEnv(NvidiaRepo, envNvidiaRepo)
	version := chartVersionOrPinned(a.ChartVersion, NvidiaVersion)
	return helmChartDoc(NvidiaRelease, NvidiaNamespace, repo, NvidiaChart, version, values), nil
}

// amdDocs renders the AMD section: the pinned cert-manager prerequisite
// HelmChart first (D2: the AMD webhooks crashloop without it), then the AMD
// GPU Operator HelmChart with in-tree/kmm driver defaults (D3).
func amdDocs(a core.ClusterAddon) ([]map[string]any, error) {
	if !a.DriverMode.ValidFor(core.AddonAMDGPU) {
		return nil, fmt.Errorf("k8saddons: amd: driver mode %q not valid for %s", a.DriverMode, core.AddonAMDGPU)
	}
	cmRepo := repoOrEnv(CertManagerRepo, envCertManagerRep)
	cmDoc := helmChartDoc(CertManagerRele, CertManagerNamespace, cmRepo, CertManagerChart, CertManagerVersion,
		"crds:\n  enabled: true\n")

	outOfTree := a.DriverMode == core.DriverModeKMM
	defaults := map[string]any{
		"deviceConfig": map[string]any{
			"spec": map[string]any{
				"driver": map[string]any{
					"enable":    outOfTree,
					"blacklist": outOfTree,
				},
			},
		},
	}
	values, err := renderValues(defaults, a.ValuesYAML)
	if err != nil {
		return nil, fmt.Errorf("k8saddons: amd: %w", err)
	}
	repo := repoOrEnv(AMDRepo, envAMDRepo)
	version := chartVersionOrPinned(a.ChartVersion, AMDVersion)
	amdDoc := helmChartDoc(AMDRelease, AMDNamespace, repo, AMDChart, version, values)
	return []map[string]any{cmDoc, amdDoc}, nil
}

// renderValues deep-merges the user's values_yaml on top of the renderer's
// baked-in defaults (risk table: unrelated user keys must not wipe
// toolkit.env) and returns the deterministic YAML text. Empty user values
// return the defaults unchanged. Malformed YAML or non-mapping documents
// are rejected (the store already blocks these on write; this is the
// fail-loud backstop).
func renderValues(defaults map[string]any, userYAML string) (string, error) {
	trimmed := strings.TrimSpace(userYAML)
	if trimmed == "" {
		b, err := yaml.Marshal(defaults)
		if err != nil {
			return "", err
		}
		return strings.TrimRight(string(b), "\n"), nil
	}
	user, err := parseMapping(trimmed)
	if err != nil {
		return "", err
	}
	merged := deepMerge(defaults, user)
	b, err := yaml.Marshal(merged)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(b), "\n"), nil
}

// parseMapping unmarshals YAML and rejects documents that are not a mapping
// (a list or scalar cannot be Helm values and would be a top-level
// injection attempt).
func parseMapping(text string) (map[string]any, error) {
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return nil, fmt.Errorf("values_yaml is not valid YAML: %w", err)
	}
	if doc == nil {
		return nil, fmt.Errorf("values_yaml is empty or not a mapping")
	}
	return doc, nil
}

// deepMerge merges override onto base recursively: nested maps merge,
// lists and scalars replace. Neither input is mutated.
func deepMerge(base, override map[string]any) map[string]any {
	out := make(map[string]any, len(base))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range override {
		if bm, ok := base[k].(map[string]any); ok {
			if om, ok2 := v.(map[string]any); ok2 {
				out[k] = deepMerge(bm, om)
				continue
			}
		}
		out[k] = v
	}
	return out
}
