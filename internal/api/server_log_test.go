package api

import (
	"bytes"
	"log"
	"net/http"
	"strings"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

func TestRedactAPIErrorSecretsQuotedPassword(t *testing.T) {
	for _, message := range []string{
		`bmc_password="two words"`,
		"bmc_password='two words'",
		`{"bmc_password":"two words"}`,
	} {
		got := redactAPIErrorSecrets(message)
		if strings.Contains(got, "two words") || !strings.Contains(got, "[redacted]") {
			t.Errorf("redactAPIErrorSecrets(%q) = %q", message, got)
		}
	}
}

func TestRedactAPIErrorSecretsGitURL(t *testing.T) {
	got := redactAPIErrorSecrets("clone https://user:sec\nret@example/repo.git and /tmp/dir\nuser:token@example.com:repo.git failed")
	for _, secret := range []string{"token", "secret", "sec\nret"} {
		if strings.Contains(got, secret) {
			t.Errorf("redactAPIErrorSecrets() disclosed %q: %q", secret, got)
		}
	}
	if !strings.Contains(got, "https://redacted@example/repo.git") || !strings.Contains(got, "redacted@example.com:repo.git") {
		t.Fatalf("redactAPIErrorSecrets() = %q, want scheme and SCP credentials redacted", got)
	}
}

func TestReadyMetadataCannotInjectLogLines(t *testing.T) {
	st := openTestStore(t)
	const mac = "aa:bb:cc:00:00:77"
	seedNode(t, st, mac)
	markOnline(t, st, mac, "10.0.0.7")
	ts := newTestAPIServer(t, newTestServer(t, st, newTestBus(t)))

	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })

	w := request(t, ts, http.MethodPost, "/api/v1/nodes/"+mac+"/ready", core.ReadyRequest{
		IP:       "10.0.0.8",
		Image:    "missing\r\napi: forged-image",
		K8sNode:  "worker\r\napi: forged-node",
		K8sReady: true,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("ready status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	got := logs.String()
	for _, forged := range []string{"\napi: forged-image", "\napi: forged-node", "\r"} {
		if strings.Contains(got, forged) {
			t.Errorf("logs contain injected metadata %q:\n%s", forged, got)
		}
	}
	for _, want := range []string{"k8s_node=workerapi: forged-node", "image=missingapi: forged-image"} {
		if !strings.Contains(got, want) {
			t.Errorf("logs missing sanitized metadata %q:\n%s", want, got)
		}
	}
}
