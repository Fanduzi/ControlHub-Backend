// Package mysql provides MySQL-backed persistence for operator presence and duration stats.
package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// PresenceRepository persists user_presence_sessions and user_presence_daily_minutes.
type PresenceRepository struct {
	db *sql.DB
}

// NewPresenceRepository creates a PresenceRepository backed by db.
func NewPresenceRepository(db *sql.DB) *PresenceRepository {
	return &PresenceRepository{db: db}
}

// RecordHeartbeat upserts the caller's client session, atomically counts at most
// one active minute per UTC minute bucket across all tabs/devices, prunes stale
// >24h sessions opportunistically, and returns live onlineCount and todayMinutes.
func (r *PresenceRepository) RecordHeartbeat(
	ctx context.Context,
	userID uint64,
	clientID, osLabel string,
	nowUTC, onlineCutoffUTC, pruneCutoffUTC time.Time,
) (int, int, error) {
	nowUTC = nowUTC.UTC().Truncate(time.Millisecond)
	bucket := nowUTC.Truncate(time.Minute)
	activityDate := bucket.Format("2006-01-02")

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("begin presence heartbeat tx: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO user_presence_sessions (user_id, client_id, os_label, last_seen_at, created_at)
		VALUES (?, ?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE
			os_label = IF(VALUES(os_label) <> '', VALUES(os_label), os_label),
			last_seen_at = GREATEST(last_seen_at, VALUES(last_seen_at))`,
		userID, clientID, osLabel, nowUTC, nowUTC,
	); err != nil {
		return 0, 0, fmt.Errorf("upsert presence session: %w", err)
	}

	// Single-statement atomic minute-bucket deduplication: MySQL evaluates
	// ON DUPLICATE KEY UPDATE assignments strictly left-to-right, so
	// active_minutes checks the prior last_counted_bucket before updating it.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO user_presence_daily_minutes (user_id, activity_date, active_minutes, last_counted_bucket, updated_at)
		VALUES (?, ?, 1, ?, ?)
		ON DUPLICATE KEY UPDATE
			active_minutes = IF(last_counted_bucket < VALUES(last_counted_bucket), active_minutes + 1, active_minutes),
			last_counted_bucket = IF(last_counted_bucket < VALUES(last_counted_bucket), VALUES(last_counted_bucket), last_counted_bucket),
			updated_at = VALUES(updated_at)`,
		userID, activityDate, bucket, nowUTC,
	); err != nil {
		return 0, 0, fmt.Errorf("upsert presence daily minutes: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("commit presence heartbeat tx: %w", err)
	}

	// Opportunistic bounded prune of stale sessions older than 24h using idx_user_presence_sessions_last_seen.
	_, _ = r.db.ExecContext(ctx, `DELETE FROM user_presence_sessions WHERE last_seen_at < ? LIMIT 500`, pruneCutoffUTC.UTC())

	var onlineCount int
	if err := r.db.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT s.user_id)
		FROM user_presence_sessions s
		JOIN users u ON u.id = s.user_id
		WHERE s.last_seen_at >= ? AND u.is_active = 1`,
		onlineCutoffUTC.UTC(),
	).Scan(&onlineCount); err != nil {
		return 0, 0, fmt.Errorf("count online users: %w", err)
	}

	var todayMinutes int
	err = r.db.QueryRowContext(ctx, `
		SELECT active_minutes
		FROM user_presence_daily_minutes
		WHERE user_id = ? AND activity_date = ?`,
		userID, activityDate,
	).Scan(&todayMinutes)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, 0, fmt.Errorf("read today presence minutes: %w", err)
	}

	return onlineCount, todayMinutes, nil
}

// ListOnlineUsers returns currently online active operators deduplicated to each
// user's most recent session within onlineCutoffUTC.
func (r *PresenceRepository) ListOnlineUsers(ctx context.Context, onlineCutoffUTC time.Time, todayDateUTC string) ([]model.OnlineUserPresence, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT ranked.user_id, u.display_name, u.avatar_key, roles.name, ranked.os_label, ranked.last_seen_at,
		       COALESCE(d.active_minutes, 0)
		FROM (
			SELECT s.user_id, s.os_label, s.last_seen_at,
			       ROW_NUMBER() OVER (PARTITION BY s.user_id ORDER BY s.last_seen_at DESC, s.client_id DESC) AS rn
			FROM user_presence_sessions s
			WHERE s.last_seen_at >= ?
		) ranked
		JOIN users u ON u.id = ranked.user_id
		JOIN roles ON roles.id = u.role_id
		LEFT JOIN user_presence_daily_minutes d ON d.user_id = ranked.user_id AND d.activity_date = ?
		WHERE ranked.rn = 1 AND u.is_active = 1
		ORDER BY ranked.last_seen_at DESC, ranked.user_id ASC
		LIMIT 500`,
		onlineCutoffUTC.UTC(), todayDateUTC,
	)
	if err != nil {
		return nil, fmt.Errorf("list online users: %w", err)
	}
	defer rows.Close()

	items := make([]model.OnlineUserPresence, 0)
	for rows.Next() {
		var item model.OnlineUserPresence
		if err := rows.Scan(
			&item.UserID,
			&item.DisplayName,
			&item.AvatarKey,
			&item.Role,
			&item.OSLabel,
			&item.LastSeenAt,
			&item.TodayMinutes,
		); err != nil {
			return nil, fmt.Errorf("scan online user presence: %w", err)
		}
		item.LastSeenAt = item.LastSeenAt.UTC()
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate online users: %w", err)
	}
	return items, nil
}

// ListDurationStats returns per-operator summed active minutes across [startDateUTC, endDateUTC].
func (r *PresenceRepository) ListDurationStats(ctx context.Context, startDateUTC, endDateUTC string) ([]model.UserDurationStat, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT u.id, u.display_name, u.avatar_key, roles.name, COALESCE(SUM(d.active_minutes), 0) AS total_minutes
		FROM user_presence_daily_minutes d
		JOIN users u ON u.id = d.user_id
		JOIN roles ON roles.id = u.role_id
		WHERE d.activity_date >= ? AND d.activity_date <= ? AND u.is_active = 1
		GROUP BY u.id, u.display_name, u.avatar_key, roles.name
		HAVING total_minutes > 0
		ORDER BY total_minutes DESC, u.id ASC
		LIMIT 500`,
		startDateUTC, endDateUTC,
	)
	if err != nil {
		return nil, fmt.Errorf("list presence duration stats: %w", err)
	}
	defer rows.Close()

	items := make([]model.UserDurationStat, 0)
	for rows.Next() {
		var item model.UserDurationStat
		if err := rows.Scan(
			&item.UserID,
			&item.DisplayName,
			&item.AvatarKey,
			&item.Role,
			&item.Minutes,
		); err != nil {
			return nil, fmt.Errorf("scan presence duration stat: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate presence duration stats: %w", err)
	}
	return items, nil
}
