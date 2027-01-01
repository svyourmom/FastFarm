package unlocker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type fakeAssetsRunner struct {
	calls [][]string
}

func (f *fakeAssetsRunner) Run(_ context.Context, _ string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, append([]string(nil), args...))
	if len(args) == 0 {
		return nil, nil
	}
	write := func(p string) error {
		return os.WriteFile(p, []byte("stub-"+filepath.Base(p)), 0o644)
	}
	switch args[0] {
	case "fw", "fw-run":
		out := args[2]
		_ = write(filepath.Join(out, "gsp_ga10x.bin"))
		_ = write(filepath.Join(out, "gsp_tu10x.bin"))
	case "extract-scrub":
		_ = write(filepath.Join(args[2], ScrubberFile))
	case "gsp-sections":
		out := args[2]
		for _, fam := range args[3:] {
			_ = write(filepath.Join(out, "fwimage_"+fam+".bin"))
			_ = write(filepath.Join(out, "fwsignature_"+fam+".bin"))
		}
	case "extract":
		out := args[2]
		_ = write(filepath.Join(out, "booter_load_ga102.bin"))
		_ = write(filepath.Join(out, "gsp_boot_desc_ga102.bin"))
		_ = write(filepath.Join(out, "gsp_boot_ga102.bin"))
	case "generate":
		_ = write(args[1])
	case "extract-ad102":
		out := args[2]
		_ = write(filepath.Join(out, "booter_load_ad102.bin"))
		_ = write(filepath.Join(out, "gsp_boot_desc_ad102.bin"))
		_ = write(filepath.Join(out, "gsp_boot_ad102.bin"))
	case "generate-ad102":
		_ = write(args[1])
	case "extract-tu10x":
		out := args[2]
		_ = write(filepath.Join(out, "booter_load_tu10x.bin"))
		_ = write(filepath.Join(out, "gsp_boot_desc_tu10x.bin"))
		_ = write(filepath.Join(out, "sec2_bl_tu10x.bin"))
	case "generate-tu10x":
		_ = write(args[len(args)-1])
	case "generate-cmp-gen3":
		_ = write(args[1])
	case "extract-tu11x":
		out := args[2]
		_ = write(filepath.Join(out, "booter_load_tu11x.bin"))
		_ = write(filepath.Join(out, "gsp_boot_desc_tu11x.bin"))
		_ = write(filepath.Join(out, "sec2_bl_tu11x.bin"))
	case "generate-tu11x":
		_ = write(args[1])
	case "slice-proven-rm-boot":
		out, fam := args[2], args[3]
		_ = write(filepath.Join(out, "gsp_boot_"+fam+".bin"))
	}
	return []byte("ok"), nil
}

func shaHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestManagerPrepareAndStatus(t *testing.T) {
	dataDir := t.TempDir()
	binDir := t.TempDir()

	// Create fake executable nvuu-assets, BOOTX64.EFI, and VERSION.
	if err := os.WriteFile(filepath.Join(binDir, "nvuu-assets"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, BootEFIName), []byte("MZ-fake-efi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "VERSION"), []byte("v2.3.0-rc7-test\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	srcData := []byte("fake-nvidia-kernel-source")
	utilsData := []byte("fake-nvidia-utils-pkg")
	provenData := []byte("fake-proven-turing-blob")

	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var body []byte
			switch r.URL.Path {
			case "/src.tar.xz":
				body = srcData
			case "/utils.pkg.tar.zst":
				body = utilsData
			case "/proven.bin":
				body = provenData
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Body:       io.NopCloser(bytes.NewReader(nil)),
					Header:     make(http.Header),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(body)),
				Header:     make(http.Header),
			}, nil
		}),
	}

	runner := &fakeAssetsRunner{}
	mgr := NewManager(dataDir, WithBinDir(binDir), WithAssetsRunner(runner), WithHTTPClient(client))
	mgr.skipPins = true
	mgr.kernelSource = SourceInput{ID: "src1", Kind: "tar", Name: "src.tar.xz", SHA: shaHex(srcData), URLs: []string{"http://unlocker.test/src.tar.xz"}}
	mgr.utilsSources = []SourceInput{
		{ID: "arch", Kind: "pkg", Name: "utils.pkg.tar.zst", SHA: shaHex(utilsData), URLs: []string{"http://unlocker.test/utils.pkg.tar.zst"}},
	}
	mgr.provenSource = SourceInput{ID: "proven", Kind: "blob", Name: "proven.bin", SHA: shaHex(provenData), URLs: []string{"http://unlocker.test/proven.bin"}}

	if err := mgr.Prepare(context.Background(), core.UnlockerPrepareRequest{
		Families: []string{FamilyGA102, FamilyTU10X},
	}, Tu10xPayloadAllGates); err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	if !mgr.FamiliesReady([]string{FamilyGA102, FamilyTU10X}) {
		t.Fatal("expected ga102 + tu10x ready after Prepare")
	}
	if mgr.FamiliesReady([]string{FamilyAD102}) {
		t.Fatal("did not expect unstaged ad102 to report ready")
	}

	st := mgr.Status(DefaultConfig(), 2)
	if !st.Available || !st.BootEFIReady || st.Version != "v2.3.0-rc7-test" || st.EligibleNodes != 2 {
		t.Fatalf("unexpected status: %+v", st)
	}
	readyMap := map[string]bool{}
	for _, f := range st.Families {
		readyMap[f.Family] = f.Ready
	}
	if !readyMap[FamilyGA102] || !readyMap[FamilyTU10X] || readyMap[FamilyAD102] || readyMap[FamilyTU11X] {
		t.Fatalf("unexpected family readiness: %+v", readyMap)
	}
}
