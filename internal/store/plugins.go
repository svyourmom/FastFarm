package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/svyourmom/fastfarm/internal/core"
)

// pluginColumns is the explicit column list for every plugins SELECT (order
// matters for scanPlugin).
const pluginColumns = `name, version, callback_url, needs_bmc_creds,
	capabilities_json, hooks_json, last_seen_at, created_at, updated_at`

// UpsertPlugin inserts or refreshes a plugin manifest and its heartbeat. The
// manifest, last_seen_at, and updated_at are replaced on every call; created_at
// is preserved when an existing plugin is updated. A zero LastSeenAt uses the
// current time, and nil capability/hook slices are stored as empty JSON arrays.
func (s *Store) UpsertPlugin(ctx context.Context, p core.Plugin) (*core.Plugin, error) {
	capabilities := p.Capabilities
	if capabilities == nil {
		capabilities = []core.PluginCapability{}
	}
	hooks := p.Hooks
	if hooks == nil {
		hooks = []string{}
	}
	capabilitiesJSON, err := json.Marshal(capabilities)
	if err != nil {
		return nil, fmt.Errorf("store: marshal capabilities for plugin %s: %w", p.Name, err)
	}
	hooksJSON, err := json.Marshal(hooks)
	if err != nil {
		return nil, fmt.Errorf("store: marshal hooks for plugin %s: %w", p.Name, err)
	}

	now := nowString()
	lastSeenAt := now
	if !p.LastSeenAt.IsZero() {
		lastSeenAt = formatTime(p.LastSeenAt)
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO plugins (name, version, callback_url, needs_bmc_creds,
			capabilities_json, hooks_json, last_seen_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET
			version = excluded.version,
			callback_url = excluded.callback_url,
			needs_bmc_creds = excluded.needs_bmc_creds,
			capabilities_json = excluded.capabilities_json,
			hooks_json = excluded.hooks_json,
			last_seen_at = excluded.last_seen_at,
			updated_at = excluded.updated_at`,
		p.Name, p.Version, p.CallbackURL, boolInt(p.NeedsBMCCreds),
		string(capabilitiesJSON), string(hooksJSON), lastSeenAt, now, now)
	if err != nil {
		return nil, fmt.Errorf("store: upsert plugin %s: %w", p.Name, err)
	}
	return s.GetPluginByName(ctx, p.Name)
}

// GetPluginByName returns the plugin with the given name, or sql.ErrNoRows
// when unknown.
func (s *Store) GetPluginByName(ctx context.Context, name string) (*core.Plugin, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+pluginColumns+` FROM plugins WHERE name = ?`, name)
	p, err := scanPlugin(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sql.ErrNoRows
		}
		return nil, fmt.Errorf("store: get plugin %s: %w", name, err)
	}
	return p, nil
}

// ListPlugins returns all plugin manifests ordered by name ascending.
func (s *Store) ListPlugins(ctx context.Context) ([]core.Plugin, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+pluginColumns+` FROM plugins ORDER BY name ASC`)
	if err != nil {
		return nil, fmt.Errorf("store: list plugins: %w", err)
	}
	defer rows.Close()
	plugins := make([]core.Plugin, 0)
	for rows.Next() {
		p, err := scanPlugin(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list plugins: %w", err)
		}
		plugins = append(plugins, *p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list plugins: %w", err)
	}
	return plugins, nil
}

// DeletePlugin removes a plugin manifest. Returns sql.ErrNoRows when the
// plugin does not exist.
func (s *Store) DeletePlugin(ctx context.Context, name string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM plugins WHERE name = ?`, name)
	if err != nil {
		return fmt.Errorf("store: delete plugin %s: %w", name, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// scanPlugin scans one plugins row (see pluginColumns) into a core.Plugin.
func scanPlugin(row rowScanner) (*core.Plugin, error) {
	var (
		p                                core.Plugin
		capabilitiesJSON, hooksJSON      string
		needsBMCCreds                    int64
		lastSeenAt, createdAt, updatedAt string
	)
	if err := row.Scan(&p.Name, &p.Version, &p.CallbackURL, &needsBMCCreds,
		&capabilitiesJSON, &hooksJSON, &lastSeenAt, &createdAt, &updatedAt); err != nil {
		return nil, err
	}
	p.NeedsBMCCreds = needsBMCCreds != 0
	if err := json.Unmarshal([]byte(capabilitiesJSON), &p.Capabilities); err != nil {
		return nil, fmt.Errorf("decode capabilities for plugin %s: %w", p.Name, err)
	}
	if err := json.Unmarshal([]byte(hooksJSON), &p.Hooks); err != nil {
		return nil, fmt.Errorf("decode hooks for plugin %s: %w", p.Name, err)
	}
	if p.Capabilities == nil {
		p.Capabilities = []core.PluginCapability{}
	}
	if p.Hooks == nil {
		p.Hooks = []string{}
	}

	var err error
	p.LastSeenAt, err = parseTime(lastSeenAt)
	if err != nil {
		return nil, fmt.Errorf("parse last_seen_at for plugin %s: %w", p.Name, err)
	}
	p.CreatedAt, err = parseTime(createdAt)
	if err != nil {
		return nil, fmt.Errorf("parse created_at for plugin %s: %w", p.Name, err)
	}
	p.UpdatedAt, err = parseTime(updatedAt)
	if err != nil {
		return nil, fmt.Errorf("parse updated_at for plugin %s: %w", p.Name, err)
	}
	return &p, nil
}
