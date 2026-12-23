package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
)

func testPlugin(name string) core.Plugin {
	return core.Plugin{
		Name:          name,
		Version:       "1.0.0",
		CallbackURL:   "http://127.0.0.1:8081",
		NeedsBMCCreds: true,
		Capabilities: []core.PluginCapability{
			{
				ID:           "image.mount",
				Label:        "Mount Remote Image",
				Scope:        core.PluginScopeNode,
				Confirm:      true,
				Danger:       true,
				RequiresTags: []string{"#gpu", "#nvme"},
				Params: []core.PluginParam{
					{
						Name: "url", Label: "Image URL", Type: core.PluginParamURL,
						Required: true, Placeholder: "https://example.test/ubuntu.iso",
					},
					{
						Name: "name", Label: "Media Name", Type: core.PluginParamString,
						Default: "ubuntu", Placeholder: "ubuntu.iso",
					},
					{
						Name: "retries", Label: "Retries", Type: core.PluginParamNumber,
						Default: float64(3),
					},
					{
						Name: "secure", Label: "Secure Boot", Type: core.PluginParamBoolean,
						Default: true,
					},
					{
						Name: "mode", Label: "Boot Mode", Type: core.PluginParamSelect,
						Default: "uefi", Options: []string{"uefi", "legacy"},
					},
				},
			},
			{
				ID:    "cluster.restart",
				Label: "Restart Cluster",
				Scope: core.PluginScopeGlobal,
			},
		},
		Hooks:      []string{"node.updated", "cluster.assigned"},
		LastSeenAt: time.Date(2026, 12, 20, 10, 11, 12, 123456789, time.UTC),
	}
}

func TestUpsertPluginRoundTrip(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	want := testPlugin("redfish")

	got, err := s.UpsertPlugin(ctx, want)
	if err != nil {
		t.Fatalf("UpsertPlugin: %v", err)
	}
	if got.CreatedAt.IsZero() || got.UpdatedAt.IsZero() {
		t.Fatalf("server timestamps are zero: created_at=%v updated_at=%v", got.CreatedAt, got.UpdatedAt)
	}
	if !got.CreatedAt.Equal(got.UpdatedAt) {
		t.Errorf("new plugin created_at/updated_at = %v/%v, want same insertion time", got.CreatedAt, got.UpdatedAt)
	}
	want.CreatedAt = got.CreatedAt
	want.UpdatedAt = got.UpdatedAt
	if !reflect.DeepEqual(got, &want) {
		t.Errorf("UpsertPlugin round trip = %+v, want %+v", got, &want)
	}

	byName, err := s.GetPluginByName(ctx, "redfish")
	if err != nil {
		t.Fatalf("GetPluginByName: %v", err)
	}
	if !reflect.DeepEqual(byName, got) {
		t.Errorf("GetPluginByName = %+v, want %+v", byName, got)
	}
}

func TestUpsertPluginRefreshPreservesCreatedAt(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	first, err := s.UpsertPlugin(ctx, testPlugin("redfish"))
	if err != nil {
		t.Fatalf("first UpsertPlugin: %v", err)
	}
	pinnedCreated := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	pinnedUpdated := time.Date(2020, 2, 3, 4, 5, 6, 0, time.UTC)
	pinnedHeartbeat := time.Date(2019, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := s.db.Exec(`
		UPDATE plugins SET created_at = ?, updated_at = ?, last_seen_at = ? WHERE name = ?`,
		formatTime(pinnedCreated), formatTime(pinnedUpdated), formatTime(pinnedHeartbeat), first.Name); err != nil {
		t.Fatalf("pin plugin timestamps: %v", err)
	}

	refresh := testPlugin("redfish")
	refresh.Version = "2.0.0"
	refresh.CallbackURL = "https://plugin.example.test:9443"
	refresh.NeedsBMCCreds = false
	refresh.Capabilities = []core.PluginCapability{
		{
			ID: "power.reboot", Label: "Reboot", Scope: core.PluginScopeNode,
			Danger: true, RequiresTags: []string{"#bmc"},
			Params: []core.PluginParam{
				{Name: "delay", Label: "Delay", Type: core.PluginParamNumber, Required: true, Default: float64(5)},
			},
		},
	}
	refresh.Hooks = []string{"node.online"}
	refresh.LastSeenAt = time.Date(2027, 1, 2, 3, 4, 5, 987654321, time.UTC)

	got, err := s.UpsertPlugin(ctx, refresh)
	if err != nil {
		t.Fatalf("refresh UpsertPlugin: %v", err)
	}
	if !got.CreatedAt.Equal(pinnedCreated) {
		t.Errorf("created_at changed on refresh: got %v, want %v", got.CreatedAt, pinnedCreated)
	}
	if !got.UpdatedAt.After(pinnedUpdated) {
		t.Errorf("updated_at was not refreshed: got %v, want after %v", got.UpdatedAt, pinnedUpdated)
	}
	if !got.LastSeenAt.Equal(refresh.LastSeenAt) {
		t.Errorf("last_seen_at = %v, want heartbeat %v", got.LastSeenAt, refresh.LastSeenAt)
	}
	if got.Version != refresh.Version || got.CallbackURL != refresh.CallbackURL || got.NeedsBMCCreds != refresh.NeedsBMCCreds {
		t.Errorf("manifest scalar fields not refreshed: %+v", got)
	}
	if !reflect.DeepEqual(got.Capabilities, refresh.Capabilities) || !reflect.DeepEqual(got.Hooks, refresh.Hooks) {
		t.Errorf("manifest JSON fields not refreshed: capabilities=%+v hooks=%+v", got.Capabilities, got.Hooks)
	}
	if n := queryInt(t, s, `SELECT COUNT(*) FROM plugins WHERE name = ?`, refresh.Name); n != 1 {
		t.Errorf("plugin rows after refresh = %d, want 1", n)
	}
}

func TestListPluginsOrderAndEmptyManifestSlices(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	plugins, err := s.ListPlugins(ctx)
	if err != nil {
		t.Fatalf("ListPlugins(empty): %v", err)
	}
	if plugins == nil || len(plugins) != 0 {
		t.Errorf("ListPlugins(empty) = %#v, want non-nil empty slice", plugins)
	}

	for _, name := range []string{"zeta", "alpha", "middle"} {
		p := core.Plugin{
			Name: name, Version: "1.0.0", CallbackURL: "http://" + name + ".example.test",
			LastSeenAt: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC),
		}
		if _, err := s.UpsertPlugin(ctx, p); err != nil {
			t.Fatalf("UpsertPlugin(%s): %v", name, err)
		}
	}

	plugins, err = s.ListPlugins(ctx)
	if err != nil {
		t.Fatalf("ListPlugins: %v", err)
	}
	wantOrder := []string{"alpha", "middle", "zeta"}
	if len(plugins) != len(wantOrder) {
		t.Fatalf("ListPlugins returned %d plugins, want %d", len(plugins), len(wantOrder))
	}
	for i, want := range wantOrder {
		if plugins[i].Name != want {
			t.Errorf("ListPlugins[%d].Name = %q, want %q", i, plugins[i].Name, want)
		}
		if plugins[i].Capabilities == nil || len(plugins[i].Capabilities) != 0 {
			t.Errorf("plugin %s capabilities = %#v, want non-nil empty slice", plugins[i].Name, plugins[i].Capabilities)
		}
		if plugins[i].Hooks == nil || len(plugins[i].Hooks) != 0 {
			t.Errorf("plugin %s hooks = %#v, want non-nil empty slice", plugins[i].Name, plugins[i].Hooks)
		}
	}
}

func TestPluginMissingRowsAndDelete(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if p, err := s.GetPluginByName(ctx, "ghost"); p != nil || !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("GetPluginByName(missing) = (%v, %v), want (nil, sql.ErrNoRows)", p, err)
	}
	if err := s.DeletePlugin(ctx, "ghost"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("DeletePlugin(missing) = %v, want sql.ErrNoRows", err)
	}

	if _, err := s.UpsertPlugin(ctx, testPlugin("delete-me")); err != nil {
		t.Fatalf("UpsertPlugin: %v", err)
	}
	if err := s.DeletePlugin(ctx, "delete-me"); err != nil {
		t.Fatalf("DeletePlugin: %v", err)
	}
	if p, err := s.GetPluginByName(ctx, "delete-me"); p != nil || !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("GetPluginByName(deleted) = (%v, %v), want (nil, sql.ErrNoRows)", p, err)
	}
	if err := s.DeletePlugin(ctx, "delete-me"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("second DeletePlugin = %v, want sql.ErrNoRows", err)
	}
}

func TestUpsertPluginJSONErrorDoesNotWrite(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	p := testPlugin("bad-json")
	p.Capabilities[0].Params[0].Default = func() {}

	if _, err := s.UpsertPlugin(ctx, p); err == nil {
		t.Fatal("UpsertPlugin with unsupported JSON value succeeded, want error")
	}
	if _, err := s.GetPluginByName(ctx, p.Name); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("plugin row exists after marshal failure: %v", err)
	}
}

func TestMigration005FromExistingV4Database(t *testing.T) {
	ctx := context.Background()
	dbFile := filepath.Join(t.TempDir(), "fastfarm.db")
	createV4Database(t, dbFile)

	s, err := Open(dbFile)
	if err != nil {
		t.Fatalf("Open(existing v4 database): %v", err)
	}
	defer s.Close()
	if n := queryInt(t, s, `SELECT COUNT(*) FROM schema_migrations`); n != 6 {
		t.Errorf("schema_migrations rows = %d, want 6", n)
	}
	if n := queryInt(t, s, `SELECT COUNT(*) FROM schema_migrations WHERE version = 5 AND filename = '005_plugins.sql'`); n != 1 {
		t.Errorf("migration 005 records = %d, want 1", n)
	}
	if n := queryInt(t, s, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'plugins'`); n != 1 {
		t.Errorf("plugins table count = %d, want 1", n)
	}
	for _, column := range []string{"bmc_ip", "bmc_user", "bmc_password"} {
		if n := queryInt(t, s, `SELECT COUNT(*) FROM pragma_table_info('nodes') WHERE name = ?`, column); n != 1 {
			t.Errorf("nodes.%s column count = %d, want 1", column, n)
		}
	}

	// The pre-migration node survives and receives empty BMC defaults; plugin
	// persistence works immediately after the additive migration.
	node, err := s.GetNodeByMAC(ctx, "AA-BB-CC-DD-EE-77")
	if err != nil {
		t.Fatalf("GetNodeByMAC(existing v4 node): %v", err)
	}
	if node.ID != "v4-node" || node.BMCIP != "" || node.BMCUser != "" || node.BMCPassword != "" {
		t.Errorf("migrated node = %+v, want preserved ID and empty BMC fields", node)
	}
	if _, err := s.UpsertPlugin(ctx, testPlugin("after-v4")); err != nil {
		t.Fatalf("UpsertPlugin after migration: %v", err)
	}

	// A second open skips 005 rather than attempting the ALTER TABLEs again.
	if err := s.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	reopened, err := Open(dbFile)
	if err != nil {
		t.Fatalf("second Open(existing v4 database): %v", err)
	}
	defer reopened.Close()
	if n := queryInt(t, reopened, `SELECT COUNT(*) FROM schema_migrations`); n != 6 {
		t.Errorf("schema_migrations rows after reopen = %d, want 6", n)
	}
	if _, err := reopened.GetPluginByName(ctx, "after-v4"); err != nil {
		t.Errorf("plugin did not survive reopen: %v", err)
	}
}

// createV4Database builds the schema and migration records produced by
// migrations 001-004 without running the current Store.Open migration loop.
func createV4Database(t *testing.T, dbFile string) {
	t.Helper()
	ctx := context.Background()
	db, err := sql.Open("sqlite", dsnFor(dbFile))
	if err != nil {
		t.Fatalf("sql.Open(v4 fixture): %v", err)
	}
	defer db.Close()

	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (
		version INTEGER PRIMARY KEY,
		filename TEXT NOT NULL UNIQUE,
		applied_at TEXT NOT NULL
	)`); err != nil {
		t.Fatalf("create v4 schema_migrations: %v", err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin v4 fixture: %v", err)
	}
	filenames := []string{"001_init.sql", "002_clusters.sql", "003_time.sql", "004_cluster_addons.sql"}
	for i, filename := range filenames {
		body, err := migrationsFS.ReadFile("migrations/" + filename)
		if err != nil {
			t.Fatalf("read v4 migration %s: %v", filename, err)
		}
		if _, err := tx.ExecContext(ctx, string(body)); err != nil {
			t.Fatalf("apply v4 migration %s: %v", filename, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_migrations (version, filename, applied_at) VALUES (?, ?, ?)`,
			i+1, filename, nowString()); err != nil {
			t.Fatalf("record v4 migration %s: %v", filename, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO nodes (id, mac, arch, status, created_at)
		VALUES ('v4-node', 'aa:bb:cc:dd:ee:77', 'x86_64', 'online',
			'2024-01-02T03:04:05.000000000Z')`); err != nil {
		t.Fatalf("insert v4 node: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit v4 fixture: %v", err)
	}

	var migrations int
	if err := db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&migrations); err != nil {
		t.Fatalf("count v4 migrations: %v", err)
	}
	if migrations != 4 {
		t.Fatalf("v4 fixture has %d migrations, want 4", migrations)
	}
	var bmcColumns int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('nodes')
		WHERE name IN ('bmc_ip', 'bmc_user', 'bmc_password')`).Scan(&bmcColumns); err != nil {
		t.Fatalf("inspect v4 node columns: %v", err)
	}
	if bmcColumns != 0 {
		t.Fatalf("v4 fixture unexpectedly has %d BMC columns", bmcColumns)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close v4 fixture: %v", err)
	}
}
