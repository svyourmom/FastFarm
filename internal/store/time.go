package store

import (
	"context"
	"database/sql"
	"fmt"
)

// MarkClockState records the clock telemetry a node reported via its
// Discovery checkin or ready heartbeat (docs/DESIGN_SPEC.md §9.8): the
// server-computed node−server offset in milliseconds, the node's IANA
// timezone, and whether its hardware RTC is kept in UTC. Nil/empty inputs
// write NULL/empty (migration 003 columns stay nullable so "unknown" never
// masquerades as "in sync"). An unknown MAC yields sql.ErrNoRows.
func (s *Store) MarkClockState(ctx context.Context, mac string, offsetMS *int64, tz string, rtcUTC *bool) error {
	nmac, err := normalizeMAC(mac)
	if err != nil {
		return err
	}
	var offset any
	if offsetMS != nil {
		offset = *offsetMS
	}
	var rtc any
	if rtcUTC != nil {
		rtc = boolInt(*rtcUTC)
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE nodes SET clock_offset_ms = ?, clock_tz = ?, rtc_utc = ?
		WHERE mac = ?`,
		offset, nullString(tz), rtc, nmac)
	if err != nil {
		return fmt.Errorf("store: mark clock state %s: %w", nmac, err)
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
