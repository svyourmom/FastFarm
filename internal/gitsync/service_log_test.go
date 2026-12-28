package gitsync

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

// failNextGitRepoUpdate fails one bookkeeping update while allowing the
// failure-recording update to reach the real store.
type failNextGitRepoUpdate struct {
	core.Store
	mu   sync.Mutex
	fail bool
}

func (s *failNextGitRepoUpdate) UpdateGitRepo(ctx context.Context, id string, patch core.GitRepoPatch) (*core.GitRepo, error) {
	s.mu.Lock()
	fail := s.fail
	s.fail = false
	s.mu.Unlock()
	if fail {
		return nil, errors.New("bookkeeping unavailable")
	}
	return s.Store.UpdateGitRepo(ctx, id, patch)
}

func (s *failNextGitRepoUpdate) failNextUpdate() {
	s.mu.Lock()
	s.fail = true
	s.mu.Unlock()
}

type recordingEventBus struct {
	mu     sync.Mutex
	events []core.Event
}

func (b *recordingEventBus) Publish(ev core.Event) {
	b.mu.Lock()
	b.events = append(b.events, ev)
	b.mu.Unlock()
}

func (b *recordingEventBus) Subscribe() core.Subscriber { return nil }

func (b *recordingEventBus) snapshot() []core.Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]core.Event(nil), b.events...)
}

func TestSyncBookkeepingFailureIsNotLoggedAsSuccess(t *testing.T) {
	ctx := context.Background()
	base := openTestStore(t)
	repo := newTestRepo(t)
	repo.write("cpu/image.yaml", cpuYAML)
	repo.commitAll("initial")
	gr := createGitRepoRow(t, base, repo.bare)

	st := &failNextGitRepoUpdate{Store: base}
	st.failNextUpdate()
	callbackCalled := false
	bus := &recordingEventBus{}
	svc := New(st,
		WithWorkDir(t.TempDir()),
		WithEventBus(bus),
		WithOnSyncComplete(func(context.Context, []core.Image) { callbackCalled = true }),
	)

	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })

	err := svc.Sync(ctx, gr.ID)
	if err == nil || !strings.Contains(err.Error(), "bookkeeping unavailable") {
		t.Fatalf("Sync error = %v, want bookkeeping failure", err)
	}
	if callbackCalled {
		t.Fatal("onSyncComplete ran despite failed repo bookkeeping")
	}
	errorEvents := 0
	for _, ev := range bus.snapshot() {
		if ev.Type == core.EventBuild {
			t.Errorf("failed bookkeeping published success event: %+v", ev)
		}
		if ev.Type == core.EventError {
			errorEvents++
		}
	}
	if errorEvents != 1 {
		t.Fatalf("failure events = %d, want 1", errorEvents)
	}
	got := logs.String()
	if strings.Contains(got, "gitsync: synced") {
		t.Fatalf("failed bookkeeping logged success: %q", got)
	}
	if !strings.Contains(got, "gitsync: sync failed") || !strings.Contains(got, "bookkeeping unavailable") {
		t.Fatalf("failure log missing bookkeeping error: %q", got)
	}

	stored, err := base.GetGitRepoByID(ctx, gr.ID)
	if err != nil {
		t.Fatalf("GetGitRepoByID: %v", err)
	}
	if stored.LastError == "" || !strings.Contains(stored.LastError, "bookkeeping unavailable") {
		t.Fatalf("LastError = %q, want bookkeeping failure", stored.LastError)
	}
}

func TestRecordFailureSanitizesLogMetadata(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	gr := createGitRepoRow(t, st, "unused")
	svc := New(st)

	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })

	svc.recordFailure(ctx, core.GitRepo{
		ID:  gr.ID,
		URL: "bad\napi: forged-url https://user:token@example/repo.git",
	}, errors.New("bad\r\napi: forged-error https://user:token@example/repo.git"))
	got := logs.String()
	for _, injected := range []string{"\napi: forged-url", "\napi: forged-error", "\r"} {
		if strings.Contains(got, injected) {
			t.Errorf("failure log contains injected metadata %q: %q", injected, got)
		}
	}
	for _, want := range []string{"badapi: forged-url", "badapi: forged-error", "https://redacted@example/repo.git"} {
		if !strings.Contains(got, want) {
			t.Errorf("failure log missing sanitized metadata %q: %q", want, got)
		}
	}
	if strings.Contains(got, "token") || strings.Contains(got, "user:token") {
		t.Errorf("failure log disclosed Git credentials: %q", got)
	}
	stored, err := st.GetGitRepoByID(ctx, gr.ID)
	if err != nil {
		t.Fatalf("GetGitRepoByID: %v", err)
	}
	if strings.Contains(stored.LastError, "token") || !strings.Contains(stored.LastError, "https://redacted@example/repo.git") {
		t.Errorf("LastError did not redact Git credentials: %q", stored.LastError)
	}
}

func TestRedactGitURL(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{input: "https://user:token@example/repo.git", want: "https://redacted@example/repo.git"},
		{input: "ssh://user:token@example/repo.git", want: "ssh://redacted@example/repo.git"},
		{input: "https://user:sec\nret@example/repo.git", want: "https://redacted@example/repo.git"},
		{input: "git@example.com:repo.git", want: "redacted@example.com:repo.git"},
		{input: "user:token@example.com:repo.git", want: "redacted@example.com:repo.git"},
		{input: "/tmp/repo.git", want: "/tmp/repo.git"},
	} {
		if got := redactGitURL(tc.input); got != tc.want {
			t.Errorf("redactGitURL(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestRecordFailureRedactsSCPAndControlCharacterCredentials(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	gr := createGitRepoRow(t, st, "unused")
	bus := &recordingEventBus{}
	svc := New(st, WithEventBus(bus))
	repoURL := "user:token@example.com:repo.git"

	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })

	svc.recordFailure(ctx, core.GitRepo{ID: gr.ID, URL: repoURL}, errors.New("clone "+repoURL+" and https://user:sec\nret@example/repo.git"))
	for name, got := range map[string]string{
		"log":       logs.String(),
		"LastError": mustGetGitRepoLastError(t, st, gr.ID),
	} {
		if strings.Contains(got, "token") || strings.Contains(got, "secret") || strings.Contains(got, "sec\nret") {
			t.Errorf("%s disclosed Git credentials: %q", name, got)
		}
		if !strings.Contains(got, "redacted@example.com:repo.git") || !strings.Contains(got, "https://redacted@example/repo.git") {
			t.Errorf("%s missing redacted URLs: %q", name, got)
		}
	}
	events := bus.snapshot()
	if len(events) != 1 {
		t.Fatalf("failure events = %d, want 1", len(events))
	}
	if got := events[0].Message; strings.Contains(got, "token") || strings.Contains(got, "secret") || strings.Contains(got, "\n") {
		t.Errorf("failure event disclosed credentials or injected a line: %q", got)
	}
}

func mustGetGitRepoLastError(t *testing.T, st core.Store, id string) string {
	t.Helper()
	repo, err := st.GetGitRepoByID(context.Background(), id)
	if err != nil {
		t.Fatalf("GetGitRepoByID: %v", err)
	}
	return repo.LastError
}
