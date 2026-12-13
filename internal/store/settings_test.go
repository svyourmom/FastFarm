package store

import (
	"context"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

func TestGetSettingUnset(t *testing.T) {
	s := newTestStore(t)
	v, err := s.GetSetting(context.Background(), core.SettingSSHPubkey)
	if err != nil {
		t.Fatalf("GetSetting: %v", err)
	}
	if v != "" {
		t.Errorf("GetSetting(unset) = %q, want empty string", v)
	}
}

func TestSetSettingUpserts(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if err := s.SetSetting(ctx, core.SettingSSHPubkey, "ssh-ed25519 AAAA... key-1"); err != nil {
		t.Fatalf("SetSetting first: %v", err)
	}
	v, err := s.GetSetting(ctx, core.SettingSSHPubkey)
	if err != nil {
		t.Fatalf("GetSetting: %v", err)
	}
	if v != "ssh-ed25519 AAAA... key-1" {
		t.Errorf("value = %q, want key-1", v)
	}

	// Second write updates the existing row instead of inserting a duplicate.
	if err := s.SetSetting(ctx, core.SettingSSHPubkey, "ssh-ed25519 AAAA... key-2"); err != nil {
		t.Fatalf("SetSetting second: %v", err)
	}
	v, err = s.GetSetting(ctx, core.SettingSSHPubkey)
	if err != nil {
		t.Fatalf("GetSetting after upsert: %v", err)
	}
	if v != "ssh-ed25519 AAAA... key-2" {
		t.Errorf("value = %q, want key-2", v)
	}
	if n := queryInt(t, s, `SELECT COUNT(*) FROM settings WHERE key = ?`, core.SettingSSHPubkey); n != 1 {
		t.Errorf("settings rows = %d, want 1 (upsert, not insert)", n)
	}
}
