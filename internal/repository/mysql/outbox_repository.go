package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/outbox"
)

// OutboxRepository persists, claims, tracks per-target fan-out, and finalizes
// durable operational events in ops_event_outbox and ops_event_deliveries.
// All eligibility and lease timestamps derive strictly from DB NOW(6).
type OutboxRepository struct {
	db *sql.DB
}

// NewOutboxRepository constructs a MySQL-backed OutboxRepository.
func NewOutboxRepository(db *sql.DB) *OutboxRepository {
	return &OutboxRepository{db: db}
}

// ClaimDue atomically claims up to limit due pending or lease-expired outbox
// rows using the single indexed claimable_at column (no OR predicate),
// enforcing per-aggregate FIFO ordering (only claiming the lowest unfinished
// row for each aggregate_id > 0), incrementing attempts AT CLAIM TIME, and
// issuing a random fencing lease_token using DB NOW(6).
func (r *OutboxRepository) ClaimDue(ctx context.Context, replicaID string, leaseTTL time.Duration, limit int) ([]outbox.Event, error) {
	if r == nil || r.db == nil || limit <= 0 {
		return nil, nil
	}
	leaseSecs := int64(leaseTTL / time.Second)
	if leaseSecs < 5 {
		leaseSecs = 5
	}

	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("begin claim outbox tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var dbNow time.Time
	if err := tx.QueryRowContext(ctx, `select now(6)`).Scan(&dbNow); err != nil {
		return nil, fmt.Errorf("read db now(6): %w", err)
	}
	dbNow = dbNow.UTC()

	rows, err := tx.QueryContext(ctx, `
		select o.id, o.event_uuid, o.event_type, o.aggregate_type, o.aggregate_id, o.aggregate_version,
		       o.dedupe_key, o.team_id, o.payload_json, o.attempts, o.max_attempts, o.created_at
		from ops_event_outbox o
		where o.status in ('pending', 'leased')
		  and o.claimable_at <= now(6)
		  and (
		      o.aggregate_id = 0
		      or not exists (
		          select 1
		          from ops_event_outbox prev
		          where prev.aggregate_type = o.aggregate_type
		            and prev.aggregate_id = o.aggregate_id
		            and prev.status in ('pending', 'leased')
		            and prev.id < o.id
		      )
		  )
		order by o.id asc
		limit ?
		for update of o skip locked
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("select due outbox events: %w", err)
	}

	claimed := make([]outbox.Event, 0, limit)
	for rows.Next() {
		var ev outbox.Event
		var teamID sql.Null[uint64]
		if scanErr := rows.Scan(
			&ev.ID,
			&ev.EventUUID,
			&ev.EventType,
			&ev.AggregateType,
			&ev.AggregateID,
			&ev.AggregateVersion,
			&ev.DedupeKey,
			&teamID,
			&ev.PayloadJSON,
			&ev.Attempts,
			&ev.MaxAttempts,
			&ev.CreatedAt,
		); scanErr != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan due outbox event: %w", scanErr)
		}
		if teamID.Valid {
			v := teamID.V
			ev.TeamID = &v
		}
		ev.Status = "leased"
		ev.Attempts++
		ev.LeaseToken = outbox.NewLeaseToken()
		ev.CreatedAt = ev.CreatedAt.UTC()
		ev.DBNow = dbNow
		claimed = append(claimed, ev)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate due outbox events: %w", err)
	}
	_ = rows.Close()

	if len(claimed) == 0 {
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("commit empty claim outbox tx: %w", err)
		}
		return nil, nil
	}

	for _, ev := range claimed {
		if _, err := tx.ExecContext(ctx, `
			update ops_event_outbox
			set status = 'leased',
			    attempts = attempts + 1,
			    lease_token = ?,
			    lease_owner = ?,
			    lease_expires_at = date_add(now(6), interval ? second),
			    claimable_at = date_add(now(6), interval ? second)
			where id = ?
		`, ev.LeaseToken, replicaID, leaseSecs, leaseSecs, ev.ID); err != nil {
			return nil, fmt.Errorf("lease outbox event %d: %w", ev.ID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit claim outbox tx: %w", err)
	}
	return claimed, nil
}

// GetIncidentState reads current incident lifecycle status and version for
// send-time staleness/supersession checks.
func (r *OutboxRepository) GetIncidentState(ctx context.Context, incidentID uint64) (string, uint64, bool, error) {
	var status string
	var version uint64
	err := r.db.QueryRowContext(ctx, `select status, version from incidents where id = ?`, incidentID).Scan(&status, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, nil
	}
	if err != nil {
		return "", 0, false, err
	}
	return status, version, true, nil
}

// EnsureTargetDeliveries idempotently creates ops_event_deliveries rows for each
// target webhook with its deterministic delivery_id and returns current states.
func (r *OutboxRepository) EnsureTargetDeliveries(ctx context.Context, outboxID uint64, eventUUID string, webhookIDs []uint64) (map[uint64]outbox.TargetDeliveryStatus, error) {
	if len(webhookIDs) == 0 {
		return map[uint64]outbox.TargetDeliveryStatus{}, nil
	}
	for _, wid := range webhookIDs {
		deliveryID := outbox.DeterministicDeliveryID(eventUUID, wid)
		if _, err := r.db.ExecContext(ctx, `
			insert ignore into ops_event_deliveries (
				outbox_id, webhook_id, delivery_id, status, attempts, next_attempt_at, created_at
			) values (?, ?, ?, 'pending', 0, now(6), now(6))
		`, outboxID, wid, deliveryID); err != nil {
			return nil, fmt.Errorf("ensure ops_event_deliveries row: %w", err)
		}
	}

	rows, err := r.db.QueryContext(ctx, `
		select webhook_id, delivery_id, status, attempts, next_attempt_at
		from ops_event_deliveries
		where outbox_id = ?
	`, outboxID)
	if err != nil {
		return nil, fmt.Errorf("load ops_event_deliveries: %w", err)
	}
	defer rows.Close()

	out := make(map[uint64]outbox.TargetDeliveryStatus, len(webhookIDs))
	for rows.Next() {
		var st outbox.TargetDeliveryStatus
		if err := rows.Scan(&st.WebhookID, &st.DeliveryID, &st.Status, &st.Attempts, &st.NextAttemptAt); err != nil {
			return nil, err
		}
		st.NextAttemptAt = st.NextAttemptAt.UTC()
		out[st.WebhookID] = st
	}
	return out, rows.Err()
}

// RecordTargetOutcome updates one per-target row in ops_event_deliveries strictly
// fenced by the active outbox lease_token so a stale replica whose lease was
// reclaimed cannot overwrite newer per-target delivery outcomes.
func (r *OutboxRepository) RecordTargetOutcome(ctx context.Context, outboxID uint64, leaseToken string, webhookID uint64, status string, httpStatus *int, lastErr string, retryDelay time.Duration) (bool, error) {
	var codeArg, errArg any
	if httpStatus != nil {
		codeArg = *httpStatus
	}
	if lastErr != "" {
		errArg = lastErr
	}
	delayMicros := retryDelay.Microseconds()
	if delayMicros < 0 {
		delayMicros = 0
	}

	var (
		res sql.Result
		err error
	)
	switch status {
	case "succeeded", "superseded":
		res, err = r.db.ExecContext(ctx, `
			update ops_event_deliveries d
			join ops_event_outbox o on o.id = d.outbox_id
			set d.status = ?,
			    d.attempts = d.attempts + 1,
			    d.http_status = ?,
			    d.last_error = null,
			    d.completed_at = now(6)
			where d.outbox_id = ? and d.webhook_id = ? and o.lease_token = ?
		`, status, codeArg, outboxID, webhookID, leaseToken)
	case "rejected":
		res, err = r.db.ExecContext(ctx, `
			update ops_event_deliveries d
			join ops_event_outbox o on o.id = d.outbox_id
			set d.status = 'rejected',
			    d.attempts = d.attempts + 1,
			    d.http_status = ?,
			    d.last_error = ?,
			    d.completed_at = now(6)
			where d.outbox_id = ? and d.webhook_id = ? and o.lease_token = ?
		`, codeArg, errArg, outboxID, webhookID, leaseToken)
	default:
		res, err = r.db.ExecContext(ctx, `
			update ops_event_deliveries d
			join ops_event_outbox o on o.id = d.outbox_id
			set d.status = 'failed',
			    d.attempts = d.attempts + 1,
			    d.http_status = ?,
			    d.last_error = ?,
			    d.next_attempt_at = date_add(now(6), interval ? microsecond)
			where d.outbox_id = ? and d.webhook_id = ? and o.lease_token = ?
		`, codeArg, errArg, delayMicros, outboxID, webhookID, leaseToken)
	}
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// CompleteWithFence finalizes or reschedules a leased outbox row strictly gated
// by its fencing lease_token (`WHERE id = ? AND lease_token = ?`). Returns
// applied=false if another replica already stole the expired lease.
func (r *OutboxRepository) CompleteWithFence(ctx context.Context, id uint64, leaseToken, status string, retryDelay time.Duration, lastErr string) (bool, error) {
	var (
		res sql.Result
		err error
	)
	var errArg any
	if lastErr != "" {
		errArg = lastErr
	}
	switch status {
	case "delivered":
		res, err = r.db.ExecContext(ctx, `
			update ops_event_outbox
			set status = 'delivered',
			    delivered_at = now(6),
			    lease_token = null,
			    lease_owner = null,
			    lease_expires_at = null,
			    last_error = null
			where id = ? and lease_token = ?
		`, id, leaseToken)
	case "superseded":
		res, err = r.db.ExecContext(ctx, `
			update ops_event_outbox
			set status = 'superseded',
			    delivered_at = now(6),
			    lease_token = null,
			    lease_owner = null,
			    lease_expires_at = null,
			    last_error = null
			where id = ? and lease_token = ?
		`, id, leaseToken)
	case "dead_letter":
		res, err = r.db.ExecContext(ctx, `
			update ops_event_outbox
			set status = 'dead_letter',
			    lease_token = null,
			    lease_owner = null,
			    lease_expires_at = null,
			    last_error = ?
			where id = ? and lease_token = ?
		`, errArg, id, leaseToken)
	default:
		delayMicros := retryDelay.Microseconds()
		if delayMicros < int64(time.Second/time.Microsecond) {
			delayMicros = int64(time.Second / time.Microsecond)
		}
		res, err = r.db.ExecContext(ctx, `
			update ops_event_outbox
			set status = 'pending',
			    claimable_at = date_add(now(6), interval ? microsecond),
			    lease_token = null,
			    lease_owner = null,
			    lease_expires_at = null,
			    last_error = ?
			where id = ? and lease_token = ?
		`, delayMicros, errArg, id, leaseToken)
	}
	if err != nil {
		return false, fmt.Errorf("complete outbox %d as %s: %w", id, status, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected == 1, nil
}

// insertOutboxEventTx idempotently enqueues one sanitized incident operational
// event inside the caller's existing MySQL transaction using DB NOW(6).
func insertOutboxEventTx(
	ctx context.Context,
	tx *sql.Tx,
	eventType string,
	aggregateID uint64,
	aggregateVersion uint64,
	dedupeKey string,
	teamID *uint64,
	payloadJSON string,
) error {
	return insertOutboxEventWithTypeTx(ctx, tx, "incident", eventType, aggregateID, aggregateVersion, dedupeKey, teamID, payloadJSON)
}

// insertOutboxEventWithTypeTx idempotently enqueues one sanitized operational
// event with an explicit aggregate_type ('incident', 'change_request',
// 'runbook_execution', 'governance_window') so distinct aggregate tables sharing
// auto-increment IDs never serialize behind each other ([W1-P0-11]).
func insertOutboxEventWithTypeTx(
	ctx context.Context,
	tx *sql.Tx,
	aggregateType string,
	eventType string,
	aggregateID uint64,
	aggregateVersion uint64,
	dedupeKey string,
	teamID *uint64,
	payloadJSON string,
) error {
	if aggregateType == "" {
		aggregateType = "incident"
	}
	var teamArg any
	if teamID != nil && *teamID > 0 {
		teamArg = *teamID
	}
	eventUUID := outbox.NewEventUUID()
	// Use ON DUPLICATE KEY UPDATE id = id (never INSERT IGNORE) so duplicate
	// dedupe_key remains idempotent while FK or truncation errors fail loudly ([P1-2]).
	_, err := tx.ExecContext(ctx, `
		insert into ops_event_outbox (
			event_uuid, event_type, aggregate_type, aggregate_id, aggregate_version, dedupe_key,
			team_id, payload_json, status, attempts, max_attempts, claimable_at, created_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, 'pending', 0, ?, now(6), now(6))
		on duplicate key update id = id
	`, eventUUID, eventType, aggregateType, aggregateID, aggregateVersion, dedupeKey, teamArg, payloadJSON, outbox.DefaultMaxAttempts)
	if err != nil {
		return fmt.Errorf("enqueue outbox event %s: %w", eventType, err)
	}
	return nil
}

var _ outbox.Store = (*OutboxRepository)(nil)
