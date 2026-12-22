package k8saddons

import (
	"errors"
	"io"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/svyourmom/fastfarm/internal/core"
)

// parseDocs splits a multi-document manifest and unmarshals every document,
// failing the test on any parse error (plan Track A: "YAML parseability of
// every rendered manifest combination").
func parseDocs(t *testing.T, manifest string) []map[string]any {
	t.Helper()
	if strings.TrimSpace(manifest) == "" {
		return nil
	}
	var docs []map[string]any
	dec := yaml.NewDecoder(strings.NewReader(manifest))
	for {
		var doc map[string]any
		err := dec.Decode(&doc)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("manifest document failed to parse: %v\nmanifest:\n%s", err, manifest)
		}
		docs = append(docs, doc)
	}
	return docs
}

// findDoc returns the first document with the given kind+name.
func findDoc(t *testing.T, docs []map[string]any, kind, name string) map[string]any {
	t.Helper()
	for _, d := range docs {
		if d["kind"] == kind {
			meta, _ := d["metadata"].(map[string]any)
			if meta != nil && meta["name"] == name {
				return d
			}
		}
	}
	t.Fatalf("no %s/%s document in manifest", kind, name)
	return nil
}

func nvidiaAddon(mode core.AddonDriverMode, valuesYAML string) core.ClusterAddon {
	return core.ClusterAddon{
		ClusterID:  "c1",
		AddonID:    core.AddonNvidiaGPU,
		Enabled:    true,
		DriverMode: mode,
		ValuesYAML: valuesYAML,
	}
}

func amdAddon(mode core.AddonDriverMode, valuesYAML string) core.ClusterAddon {
	return core.ClusterAddon{
		ClusterID:  "c1",
		AddonID:    core.AddonAMDGPU,
		Enabled:    true,
		DriverMode: mode,
		ValuesYAML: valuesYAML,
	}
}

func TestRenderEmpty(t *testing.T) {
	// All-disabled and empty input both render nothing: the API answers 204
	// and the agent removes the manifest file (Track A/C).
	for name, addons := range map[string][]core.ClusterAddon{
		"nil":          nil,
		"empty":        {},
		"all-disabled": {{ClusterID: "c1", AddonID: core.AddonNvidiaGPU, Enabled: false, DriverMode: core.DriverModePreinstalled}},
	} {
		manifest, digest, err := Render(addons)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", name, err)
		}
		if manifest != "" || digest != "" {
			t.Fatalf("%s: expected empty manifest+digest, got %q/%q", name, manifest, digest)
		}
	}
}

func TestRenderDeterministic(t *testing.T) {
	addons := []core.ClusterAddon{
		nvidiaAddon(core.DriverModeOperator, ""),
		amdAddon(core.DriverModeKMM, "resources:\n  limits:\n    cpu: 2\n"),
	}
	m1, d1, err := Render(addons)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	m2, d2, err := Render(addons)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if m1 != m2 || d1 != d2 {
		t.Fatal("Render is not deterministic across identical inputs")
	}
	if len(d1) != 64 {
		t.Fatalf("digest %q is not a 64-char hex SHA-256", d1)
	}
}

func TestRenderRejectsBadInput(t *testing.T) {
	if _, _, err := Render([]core.ClusterAddon{{ClusterID: "c1", AddonID: "nope", Enabled: true}}); err == nil {
		t.Fatal("expected error for unknown add-on ID")
	}
	if _, _, err := Render([]core.ClusterAddon{nvidiaAddon(core.DriverModeKMM, "")}); err == nil {
		t.Fatal("expected error for NVIDIA addon with AMD driver mode")
	}
	if _, _, err := Render([]core.ClusterAddon{amdAddon(core.DriverModeOperator, "")}); err == nil {
		t.Fatal("expected error for AMD addon with NVIDIA driver mode")
	}
	if _, _, err := Render([]core.ClusterAddon{nvidiaAddon(core.DriverModePreinstalled, ":::not yaml:::\n\tbad: [")}); err == nil {
		t.Fatal("expected error for malformed values_yaml")
	}
	if _, _, err := Render([]core.ClusterAddon{nvidiaAddon(core.DriverModePreinstalled, "- just\n- a\n- list\n")}); err == nil {
		t.Fatal("expected error for non-mapping values_yaml")
	}
}

func TestRenderNvidiaPreinstalled(t *testing.T) {
	manifest, _, err := Render([]core.ClusterAddon{nvidiaAddon(core.DriverModePreinstalled, "")})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	docs := parseDocs(t, manifest)
	if len(docs) != 1 {
		t.Fatalf("expected 1 HelmChart, got %d docs", len(docs))
	}
	hc := findDoc(t, docs, "HelmChart", NvidiaRelease)
	meta := hc["metadata"].(map[string]any)
	if meta["namespace"] != helmChartNamespace {
		t.Fatalf("unexpected HelmChart metadata.namespace: %v", meta["namespace"])
	}
	spec := hc["spec"].(map[string]any)
	if spec["repo"] != NvidiaRepo || spec["chart"] != NvidiaChart || spec["version"] != NvidiaVersion {
		t.Fatalf("unexpected pinned chart spec: %v", spec)
	}
	if spec["targetNamespace"] != NvidiaNamespace || spec["createNamespace"] != true {
		t.Fatalf("unexpected targetNamespace/createNamespace: %v / %v", spec["targetNamespace"], spec["createNamespace"])
	}
	values := parseValues(t, spec["valuesContent"].(string))
	// D3: preinstalled => driver.enabled false and no toolkit daemonset.
	// The GPU image bakes the toolkit in and k3s detects its runtime at
	// startup; running this daemonset would reload containerd after boot.
	driver := values["driver"].(map[string]any)
	if driver["enabled"] != false {
		t.Fatalf("preinstalled must set driver.enabled=false, got %v", driver["enabled"])
	}
	toolkit := values["toolkit"].(map[string]any)
	if toolkit["enabled"] != false {
		t.Fatalf("preinstalled must set toolkit.enabled=false, got %v", toolkit["enabled"])
	}
	if _, ok := toolkit["env"]; ok {
		t.Fatalf("preinstalled must not configure the toolkit daemonset env: %v", toolkit["env"])
	}
}

func TestRenderNvidiaOperator(t *testing.T) {
	manifest, _, err := Render([]core.ClusterAddon{nvidiaAddon(core.DriverModeOperator, "")})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	docs := parseDocs(t, manifest)
	hc := findDoc(t, docs, "HelmChart", NvidiaRelease)
	values := parseValues(t, hc["spec"].(map[string]any)["valuesContent"].(string))
	driver := values["driver"].(map[string]any)
	if driver["enabled"] != true {
		t.Fatalf("operator mode must set driver.enabled=true, got %v", driver["enabled"])
	}
	toolkit := values["toolkit"].(map[string]any)
	if toolkit["enabled"] != true {
		t.Fatalf("operator mode must keep toolkit.enabled=true, got %v", toolkit["enabled"])
	}
	// D2: operator-managed mode retains the k3s containerd wiring.
	env := toolkit["env"].([]any)
	if len(env) != 4 {
		t.Fatalf("expected 4 toolkit env vars, got %d", len(env))
	}
	wantEnv := map[string]string{
		"CONTAINERD_CONFIG":         "/var/lib/rancher/k3s/agent/etc/containerd/config.toml",
		"CONTAINERD_SOCKET":         "/run/k3s/containerd/containerd.sock",
		"CONTAINERD_RUNTIME_CLASS":  "nvidia",
		"CONTAINERD_SET_AS_DEFAULT": "true",
	}
	for _, e := range env {
		em := e.(map[string]any)
		if want, ok := wantEnv[em["name"].(string)]; !ok || em["value"] != want {
			t.Fatalf("unexpected toolkit env var %v", em)
		}
	}
}

// parseValues unmarshals a valuesContent string into a map for assertions.
func parseValues(t *testing.T, valuesYAML string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := yaml.Unmarshal([]byte(valuesYAML), &m); err != nil {
		t.Fatalf("valuesContent failed to parse: %v\n%s", err, valuesYAML)
	}
	return m
}

func TestRenderAmdInTree(t *testing.T) {
	manifest, _, err := Render([]core.ClusterAddon{amdAddon(core.DriverModeInTree, "")})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	docs := parseDocs(t, manifest)
	// cert-manager prerequisite + AMD operator (D2).
	if len(docs) != 2 {
		t.Fatalf("expected cert-manager + AMD HelmCharts, got %d docs", len(docs))
	}
	cm := findDoc(t, docs, "HelmChart", CertManagerRele)
	cmSpec := cm["spec"].(map[string]any)
	if cmSpec["repo"] != CertManagerRepo || cmSpec["chart"] != CertManagerChart || cmSpec["version"] != CertManagerVersion {
		t.Fatalf("unexpected cert-manager spec: %v", cmSpec)
	}
	if cmSpec["targetNamespace"] != CertManagerNamespace || cmSpec["createNamespace"] != true {
		t.Fatalf("unexpected cert-manager targetNamespace/createNamespace: %v / %v", cmSpec["targetNamespace"], cmSpec["createNamespace"])
	}
	cmValues := parseValues(t, cmSpec["valuesContent"].(string))
	crds := cmValues["crds"].(map[string]any)
	if crds["enabled"] != true {
		t.Fatalf("cert-manager must install CRDs (crds.enabled=true), got %v", crds["enabled"])
	}
	hc := findDoc(t, docs, "HelmChart", AMDRelease)
	spec := hc["spec"].(map[string]any)
	if spec["repo"] != AMDRepo || spec["chart"] != AMDChart || spec["version"] != AMDVersion {
		t.Fatalf("unexpected AMD chart spec: %v", spec)
	}
	if spec["targetNamespace"] != AMDNamespace || spec["createNamespace"] != true {
		t.Fatalf("unexpected AMD targetNamespace/createNamespace: %v / %v", spec["targetNamespace"], spec["createNamespace"])
	}
	values := parseValues(t, spec["valuesContent"].(string))
	driver := values["deviceConfig"].(map[string]any)["spec"].(map[string]any)["driver"].(map[string]any)
	// D3: in-tree => driver.enable false, blacklist false.
	if driver["enable"] != false || driver["blacklist"] != false {
		t.Fatalf("in-tree must disable out-of-tree driver+blacklist, got %v", driver)
	}
}

func TestRenderAmdKmm(t *testing.T) {
	manifest, _, err := Render([]core.ClusterAddon{amdAddon(core.DriverModeKMM, "")})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	docs := parseDocs(t, manifest)
	hc := findDoc(t, docs, "HelmChart", AMDRelease)
	values := parseValues(t, hc["spec"].(map[string]any)["valuesContent"].(string))
	driver := values["deviceConfig"].(map[string]any)["spec"].(map[string]any)["driver"].(map[string]any)
	if driver["enable"] != true || driver["blacklist"] != true {
		t.Fatalf("kmm must enable out-of-tree driver+blacklist, got %v", driver)
	}
}

func TestRenderBothOperators(t *testing.T) {
	addons := []core.ClusterAddon{
		nvidiaAddon(core.DriverModePreinstalled, ""),
		amdAddon(core.DriverModeInTree, ""),
	}
	manifest, _, err := Render(addons)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	docs := parseDocs(t, manifest)
	// NVIDIA + cert-manager + AMD = 3 docs, canonical order:
	// NVIDIA before AMD (core.AllClusterAddonIDs), cert-manager first inside AMD.
	if len(docs) != 3 {
		t.Fatalf("expected 3 docs, got %d", len(docs))
	}
	names := []string{NvidiaRelease, CertManagerRele, AMDRelease}
	for i, d := range docs {
		if d["kind"] != "HelmChart" {
			t.Fatalf("doc %d: expected kind HelmChart, got %s", i, d["kind"])
		}
		meta := d["metadata"].(map[string]any)
		if meta["name"] != names[i] {
			t.Fatalf("doc %d: expected name %s, got %v", i, names[i], meta["name"])
		}
	}
}

func TestRenderValuesDeepMerge(t *testing.T) {
	// Operator mode: a user override must not wipe the baked-in k3s
	// toolkit.env (risk table), while unrelated user keys land on top of the
	// defaults.
	user := `
monitoring:
  enabled: true
toolkit:
  env:
    - name: CUSTOM_VAR
      value: custom
`
	manifest, _, err := Render([]core.ClusterAddon{nvidiaAddon(core.DriverModeOperator, user)})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	docs := parseDocs(t, manifest)
	hc := findDoc(t, docs, "HelmChart", NvidiaRelease)
	values := parseValues(t, hc["spec"].(map[string]any)["valuesContent"].(string))
	mon := values["monitoring"].(map[string]any)
	if mon["enabled"] != true {
		t.Fatal("user key monitoring.enabled not merged")
	}
	driver := values["driver"].(map[string]any)
	if driver["enabled"] != true {
		t.Fatal("default driver.enabled=true must survive user override")
	}
	toolkit := values["toolkit"].(map[string]any)
	if toolkit["enabled"] != true {
		t.Fatal("default toolkit.enabled=true must survive user override")
	}
	env := toolkit["env"].([]any)
	if len(env) != 1 {
		t.Fatalf("user toolkit.env list replaces defaults wholesale, got %d entries", len(env))
	}
}

func TestRenderAirgapOverrides(t *testing.T) {
	t.Setenv(envNvidiaRepo, "https://harbor.lan/chartrepo/nvidia")
	t.Setenv(envAMDRepo, "https://harbor.lan/chartrepo/amd")
	t.Setenv(envCertManagerRep, "https://harbor.lan/chartrepo/jetstack")
	addons := []core.ClusterAddon{
		nvidiaAddon(core.DriverModePreinstalled, ""),
		amdAddon(core.DriverModeInTree, ""),
	}
	manifest, _, err := Render(addons)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	docs := parseDocs(t, manifest)
	for _, name := range []string{NvidiaRelease, AMDRelease, CertManagerRele} {
		hc := findDoc(t, docs, "HelmChart", name)
		repo := hc["spec"].(map[string]any)["repo"].(string)
		if !strings.HasPrefix(repo, "https://harbor.lan/") {
			t.Fatalf("%s: airgap override not applied, repo=%s", name, repo)
		}
	}
}

func TestRenderChartVersionOverride(t *testing.T) {
	a := nvidiaAddon(core.DriverModePreinstalled, "")
	a.ChartVersion = "v24.9.0"
	manifest, _, err := Render([]core.ClusterAddon{a})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	docs := parseDocs(t, manifest)
	hc := findDoc(t, docs, "HelmChart", NvidiaRelease)
	if v := hc["spec"].(map[string]any)["version"]; v != "v24.9.0" {
		t.Fatalf("expected explicit chart version v24.9.0, got %v", v)
	}
}
