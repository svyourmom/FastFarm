package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
	"github.com/svyourmom/fastfarm/internal/store"
)

func setRebootFlagForTest(t *testing.T, st *store.Store, id string, requested bool) {
	t.Helper()
	if _, err := st.UpdateNode(context.Background(), id, core.NodePatch{RebootRequested: &requested}); err != nil {
		t.Fatalf("UpdateNode(reboot_requested=%v): %v", requested, err)
	}
}

func requireRebootFlagForTest(t *testing.T, st *store.Store, id string, want bool) {
	t.Helper()
	n, err := st.GetNodeByID(context.Background(), id)
	if err != nil {
		t.Fatalf("GetNodeByID(%s): %v", id, err)
	}
	if n.RebootRequested != want {
		t.Errorf("node %s reboot_requested = %v, want %v", id, n.RebootRequested, want)
	}
}

func TestNodeRebootRequestAndCancel(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)
	ctx := context.Background()

	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		if w := request(t, ts, method, "/api/v1/nodes/missing/reboot", nil); w.Code != http.StatusNotFound {
			t.Errorf("%s missing reboot: status = %d, want 404", method, w.Code)
		}
	}

	offline := seedNode(t, st, "aa:bb:cc:00:01:01")
	if w := request(t, ts, http.MethodPost, "/api/v1/nodes/"+offline.ID+"/reboot", nil); w.Code != http.StatusConflict {
		t.Fatalf("non-online reboot: status = %d, want 409 (%s)", w.Code, w.Body.String())
	} else if !strings.Contains(w.Body.String(), "in-band reboot requires an online node") {
		t.Errorf("non-online reboot error does not explain the requirement: %s", w.Body.String())
	}

	online := seedNode(t, st, "aa:bb:cc:00:01:02")
	markOnline(t, st, online.MAC, "192.0.2.10")
	sse := openSSE(t, ts)
	w := request(t, ts, http.MethodPost, "/api/v1/nodes/"+online.ID+"/reboot", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("request reboot: status = %d (%s)", w.Code, w.Body.String())
	}
	if dto := decode[core.NodeDTO](t, w); !dto.RebootRequested {
		t.Error("request reboot response omitted reboot_requested=true")
	}
	requireRebootFlagForTest(t, st, online.ID, true)
	if ev, ok := sse.Event(3 * time.Second); !ok || ev.Type != core.EventBoot || ev.NodeID != online.ID {
		t.Errorf("request reboot event = %+v, %v; want EventBoot for node", ev, ok)
	}

	for i := 0; i < 2; i++ {
		w = request(t, ts, http.MethodDelete, "/api/v1/nodes/"+online.ID+"/reboot", nil)
		if w.Code != http.StatusOK {
			t.Fatalf("cancel reboot %d: status = %d (%s)", i+1, w.Code, w.Body.String())
		}
		if dto := decode[core.NodeDTO](t, w); dto.RebootRequested {
			t.Errorf("cancel reboot %d response still has reboot_requested=true", i+1)
		}
		requireRebootFlagForTest(t, st, online.ID, false)
	}

	stored, err := st.GetNodeByID(ctx, online.ID)
	if err != nil {
		t.Fatalf("GetNodeByID: %v", err)
	}
	if stored.Status != core.StatusOnline {
		t.Errorf("reboot request/cancel changed node status to %q", stored.Status)
	}
}

func TestReadyDeliversRebootRequestOnce(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)
	const mac = "aa:bb:cc:00:01:03"
	n := seedNode(t, st, mac)
	markOnline(t, st, mac, "192.0.2.11")
	setRebootFlagForTest(t, st, n.ID, true)

	ready := func() *httptest.ResponseRecorder {
		t.Helper()
		return request(t, ts, http.MethodPost, "/api/v1/nodes/"+mac+"/ready", core.ReadyRequest{
			IP: "192.0.2.11", Image: "",
		})
	}
	first := ready()
	if first.Code != http.StatusOK {
		t.Fatalf("first ready: status = %d (%s)", first.Code, first.Body.String())
	}
	if node := decode[core.Node](t, first); !node.RebootRequested {
		t.Error("first ready response omitted reboot_requested=true")
	}
	requireRebootFlagForTest(t, st, n.ID, false)

	second := ready()
	if second.Code != http.StatusOK {
		t.Fatalf("second ready: status = %d (%s)", second.Code, second.Body.String())
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(second.Body.Bytes(), &wire); err != nil {
		t.Fatalf("decode second ready response: %v", err)
	}
	if _, present := wire["reboot_requested"]; present {
		t.Errorf("second ready response repeated reboot_requested: %s", second.Body.String())
	}
}

func TestIPXEClearsStaleRebootRequest(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(t *testing.T, st *store.Store, srv *Server) *core.Node
		wantBody string
	}{
		{
			name: "discovery",
			setup: func(t *testing.T, st *store.Store, srv *Server) *core.Node {
				stageDiscoveryBundle(t, srv, core.ArchX86_64)
				n := seedNode(t, st, "aa:bb:cc:00:02:01")
				setRebootFlagForTest(t, st, n.ID, true)
				return n
			},
			wantBody: "/assets/discovery-x86_64/vmlinuz",
		},
		{
			name: "image",
			setup: func(t *testing.T, st *store.Store, srv *Server) *core.Node {
				img := createReadyImage(t, st, "reboot-image", nil)
				n := seedNode(t, st, "aa:bb:cc:00:02:02")
				booting := core.StatusBooting
				pin := img.ID
				if _, err := st.UpdateNode(context.Background(), n.ID, core.NodePatch{Status: &booting, PinnedImageID: &pin}); err != nil {
					t.Fatalf("UpdateNode(booting, pinned image): %v", err)
				}
				setRebootFlagForTest(t, st, n.ID, true)
				return n
			},
			wantBody: "kernel http://",
		},
		{
			name: "exit",
			setup: func(t *testing.T, st *store.Store, srv *Server) *core.Node {
				n := seedNode(t, st, "aa:bb:cc:00:02:03")
				disabled := core.StatusDisabled
				if _, err := st.UpdateNode(context.Background(), n.ID, core.NodePatch{Status: &disabled}); err != nil {
					t.Fatalf("UpdateNode(disabled): %v", err)
				}
				setRebootFlagForTest(t, st, n.ID, true)
				return n
			},
			wantBody: "#!ipxe\nexit",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := openTestStore(t)
			bus := newTestBus(t)
			srv := newTestServer(t, st, bus)
			ts := newTestAPIServer(t, srv)
			n := tt.setup(t, st, srv)
			w := request(t, ts, http.MethodGet, "/boot/"+n.MAC+".ipxe", nil)
			if w.Code != http.StatusOK {
				t.Fatalf("GET iPXE: status = %d (%s)", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), tt.wantBody) {
				t.Errorf("iPXE body missing %q:\n%s", tt.wantBody, w.Body.String())
			}
			requireRebootFlagForTest(t, st, n.ID, false)
		})
	}
}

func TestCheckinClearsStaleRebootRequest(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	srv := newTestServer(t, st, bus)
	ts := newTestAPIServer(t, srv)
	const mac = "aa:bb:cc:00:03:01"

	// No ready image keeps the node discovering, so only the explicit checkin
	// cleanup—not a discovering-to-booting status transition—can clear the flag.
	if w := request(t, ts, http.MethodPost, "/api/v1/checkin", gpuReport(mac)); w.Code != http.StatusOK {
		t.Fatalf("first checkin: status = %d (%s)", w.Code, w.Body.String())
	}
	n, err := st.GetNodeByMAC(context.Background(), mac)
	if err != nil {
		t.Fatalf("GetNodeByMAC: %v", err)
	}
	setRebootFlagForTest(t, st, n.ID, true)

	if w := request(t, ts, http.MethodPost, "/api/v1/checkin", gpuReport(mac)); w.Code != http.StatusOK {
		t.Fatalf("second checkin: status = %d (%s)", w.Code, w.Body.String())
	}
	requireRebootFlagForTest(t, st, n.ID, false)
}

func TestOfflineSweepClearsStaleRebootRequest(t *testing.T) {
	st := openTestStore(t)
	bus := newTestBus(t)
	const mac = "aa:bb:cc:00:04:01"
	n := seedNode(t, st, mac)
	markOnline(t, st, mac, "192.0.2.12")
	setRebootFlagForTest(t, st, n.ID, true)

	sw := NewOfflineSweeper(st, bus).
		WithThreshold(time.Minute).
		WithSweeperNow(func() time.Time { return time.Now().Add(time.Hour) })
	flipped, err := sw.SweepOnce(context.Background())
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if flipped != 1 {
		t.Errorf("SweepOnce flipped = %d, want 1", flipped)
	}
	requireRebootFlagForTest(t, st, n.ID, false)
}
