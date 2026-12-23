package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/svyourmom/fastfarm/internal/core"
)

// ApplyInventoryImport applies a validated portable-inventory document in one
// immediate SQLite transaction. Existing nodes keep their discovery and live
// state unless the entry explicitly disables them or re-enables a disabled
// node. Omitted passwords never overwrite stored credentials.
func (s *Store) ApplyInventoryImport(ctx context.Context, entries []core.InventoryNodeUpsert) ([]core.Node, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("store: begin inventory import: %w", err)
	}
	defer tx.Rollback()

	seen := make(map[string]struct{}, len(entries))
	ids := make([]string, 0, len(entries))
	for i, entry := range entries {
		mac, err := normalizeMAC(entry.MAC)
		if err != nil {
			return nil, fmt.Errorf("store: inventory entry %d: %w", i, err)
		}
		if _, duplicate := seen[mac]; duplicate {
			return nil, fmt.Errorf("store: inventory import duplicate MAC %s", mac)
		}
		seen[mac] = struct{}{}

		existing, err := getNodeTx(ctx, tx, `mac = ?`, mac)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("store: inventory import node %s: %w", mac, err)
		}

		var id string
		if errors.Is(err, sql.ErrNoRows) {
			id, err = newID()
			if err != nil {
				return nil, err
			}
			status := core.StatusDiscovering
			if entry.Disabled {
				status = core.StatusDisabled
			}
			_, err = tx.ExecContext(ctx, `
				INSERT INTO nodes (
					id, mac, system_uuid, hostname, arch, status, ip_address,
					bmc_ip, bmc_user, bmc_password, pinned_image_id,
					pending_pinned_image, last_booted_image_id, last_seen_at, created_at
				) VALUES (?, ?, NULL, ?, '', ?, NULL, ?, ?, ?, ?, ?, NULL, NULL, ?)`,
				id, mac, nullString(entry.Hostname), string(status), entry.BMCIP, entry.BMCUser,
				entry.BMCPassword, nullString(entry.PinnedImageID), entry.PendingPinnedImage, nowString())
			if err != nil {
				return nil, fmt.Errorf("store: inventory import create %s: %w", mac, err)
			}
		} else {
			id = existing.ID
			status := existing.Status
			if entry.Disabled {
				status = core.StatusDisabled
			} else if status == core.StatusDisabled {
				status = core.StatusOffline
				if existing.Arch == "" {
					status = core.StatusDiscovering
				}
			}
			password := existing.BMCPassword
			if entry.UpdateBMCPassword && entry.BMCPassword != "" {
				password = entry.BMCPassword
			}
			_, err = tx.ExecContext(ctx, `
				UPDATE nodes SET hostname = ?, status = ?, bmc_ip = ?, bmc_user = ?,
					bmc_password = ?, pinned_image_id = ?, pending_pinned_image = ?
				WHERE id = ?`,
				nullString(entry.Hostname), string(status), entry.BMCIP, entry.BMCUser,
				password, nullString(entry.PinnedImageID), entry.PendingPinnedImage, id)
			if err != nil {
				return nil, fmt.Errorf("store: inventory import update %s: %w", mac, err)
			}
		}
		ids = append(ids, id)

		if err := replaceInventoryManualTags(ctx, tx, id, entry.ManualTags); err != nil {
			return nil, fmt.Errorf("store: inventory import tags for %s: %w", mac, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: commit inventory import: %w", err)
	}
	result := make([]core.Node, 0, len(ids))
	for _, id := range ids {
		n, err := s.GetNodeByID(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("store: read imported node %s: %w", id, err)
		}
		result = append(result, *n)
	}
	return result, nil
}

func getNodeTx(ctx context.Context, tx *sql.Tx, where string, args ...any) (*core.Node, error) {
	row := tx.QueryRowContext(ctx, `SELECT `+nodeColumns+` FROM nodes WHERE `+where, args...)
	return scanNode(row)
}

func replaceInventoryManualTags(ctx context.Context, tx *sql.Tx, nodeID string, tags []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM node_tags WHERE node_id = ? AND source = ?`, nodeID, string(core.TagManual)); err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(tags))
	for _, raw := range tags {
		tag := normalizeInventoryTag(raw)
		if tag == "" {
			continue
		}
		if _, duplicate := seen[tag]; duplicate {
			continue
		}
		seen[tag] = struct{}{}

		// node_tags has one row per node/tag. Auto-derived tags win collisions,
		// matching the node PATCH behavior.
		var one int
		err := tx.QueryRowContext(ctx,
			`SELECT 1 FROM node_tags WHERE node_id = ? AND tag = ? AND source = ?`,
			nodeID, tag, string(core.TagAuto)).Scan(&one)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO node_tags (node_id, tag, source) VALUES (?, ?, ?)`,
			nodeID, tag, string(core.TagManual)); err != nil {
			return err
		}
	}
	return nil
}

func normalizeInventoryTag(raw string) string {
	tag := strings.ToLower(strings.TrimSpace(raw))
	if tag == "" {
		return ""
	}
	if !strings.HasPrefix(tag, "#") {
		tag = "#" + tag
	}
	return tag
}

// ResolvePendingPinsForImage atomically resolves pending image-name pins. An
// explicit pin is never displaced by a later image creation or rename.
func (s *Store) ResolvePendingPinsForImage(ctx context.Context, imageName, imageID string) (int, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE nodes SET pinned_image_id = ?, pending_pinned_image = ''
		WHERE pending_pinned_image = ? AND pinned_image_id IS NULL`, imageID, imageName)
	if err != nil {
		return 0, fmt.Errorf("store: resolve pending image pins %q: %w", imageName, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), nil
}
