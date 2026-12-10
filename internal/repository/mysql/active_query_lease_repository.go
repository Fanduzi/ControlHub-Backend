package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// ActiveQueryLeaseRepository persists multi-replica in-flight query leases and
// cross-replica cancellation signals in MySQL.
type ActiveQueryLeaseRepository struct {
	db *sql.DB
}

// NewActiveQueryLeaseRepository constructs a MySQL-backed lease store for
// multi-replica active query coordination.
func NewActiveQueryLeaseRepository(db *sql.DB) *ActiveQueryLeaseRepository {
	return &ActiveQueryLeaseRepository{db: db}
}

// UpsertLease inserts or refreshes one in-flight active query lease row.
func (r *ActiveQueryLeaseRepository) UpsertLease(ctx context.Context, lease service.ActiveQueryLease) error {
	_, err := r.db.ExecContext(ctx, `
		insert into active_query_leases (
			active_id, replica_id, target_resource_id, target_display_name, engine,
			database_name, schema_name, actor_type, actor_user_id, actor_email,
			actor_machine_principal_id, actor_machine_principal_name, owner_user_id,
			started_at, heartbeat_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		on duplicate key update
			replica_id = values(replica_id),
			heartbeat_at = values(heartbeat_at)
	`,
		lease.ActiveID,
		lease.ReplicaID,
		lease.TargetResourceID,
		lease.TargetDisplayName,
		lease.Engine,
		lease.Database,
		nullableStringArg(lease.Schema),
		string(lease.ActorType),
		nullableUint64Arg(lease.ActorUserID),
		nullableStringArg(lease.ActorEmail),
		nullableUint64Arg(lease.ActorMachinePrincipalID),
		nullableStringArg(lease.ActorMachinePrincipalName),
		nullableUint64Arg(lease.OwnerUserID),
		lease.StartedAt.UTC(),
		lease.HeartbeatAt.UTC(),
	)
	if err != nil {
		return fmt.Errorf("upsert active query lease: %w", err)
	}
	return nil
}

// DeleteLease removes an active query lease row when execution finishes.
func (r *ActiveQueryLeaseRepository) DeleteLease(ctx context.Context, activeID string) error {
	if _, err := r.db.ExecContext(ctx, `delete from active_query_leases where active_id = ?`, activeID); err != nil {
		return fmt.Errorf("delete active query lease: %w", err)
	}
	return nil
}

// HeartbeatLeases updates heartbeat_at for all activeIDs owned by replicaID.
func (r *ActiveQueryLeaseRepository) HeartbeatLeases(ctx context.Context, replicaID string, activeIDs []string, now time.Time) error {
	if len(activeIDs) == 0 {
		return nil
	}
	placeholders := make([]string, len(activeIDs))
	args := make([]any, 0, len(activeIDs)+2)
	args = append(args, now.UTC(), replicaID)
	for i, id := range activeIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}
	query := fmt.Sprintf(
		`update active_query_leases set heartbeat_at = ? where replica_id = ? and active_id in (%s)`,
		strings.Join(placeholders, ","),
	)
	if _, err := r.db.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("heartbeat active query leases: %w", err)
	}
	return nil
}

// ListLiveLeases returns all active query leases whose heartbeat_at >= cutoff.
func (r *ActiveQueryLeaseRepository) ListLiveLeases(ctx context.Context, cutoff time.Time) ([]service.ActiveQueryLease, error) {
	rows, err := r.db.QueryContext(ctx, `
		select active_id, replica_id, target_resource_id, target_display_name, engine,
		       database_name, schema_name, actor_type, actor_user_id, actor_email,
		       actor_machine_principal_id, actor_machine_principal_name, owner_user_id,
		       started_at, heartbeat_at, cancel_requested_at, killed_by_user_id
		from active_query_leases
		where heartbeat_at >= ?
		order by started_at asc, active_id asc
	`, cutoff.UTC())
	if err != nil {
		return nil, fmt.Errorf("list live active query leases: %w", err)
	}
	defer rows.Close()

	out := make([]service.ActiveQueryLease, 0)
	for rows.Next() {
		lease, err := scanActiveQueryLease(rows)
		if err != nil {
			return nil, fmt.Errorf("scan active query lease: %w", err)
		}
		out = append(out, lease)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active query leases: %w", err)
	}
	return out, nil
}

// GetLiveLease returns one live active query lease by active_id if its
// heartbeat_at >= cutoff, or (nil, nil) if absent/expired.
func (r *ActiveQueryLeaseRepository) GetLiveLease(ctx context.Context, activeID string, cutoff time.Time) (*service.ActiveQueryLease, error) {
	row := r.db.QueryRowContext(ctx, `
		select active_id, replica_id, target_resource_id, target_display_name, engine,
		       database_name, schema_name, actor_type, actor_user_id, actor_email,
		       actor_machine_principal_id, actor_machine_principal_name, owner_user_id,
		       started_at, heartbeat_at, cancel_requested_at, killed_by_user_id
		from active_query_leases
		where active_id = ? and heartbeat_at >= ?
	`, activeID, cutoff.UTC())
	lease, err := scanActiveQueryLease(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get live active query lease: %w", err)
	}
	return &lease, nil
}

// RequestCancel atomically sets cancel_requested_at and killed_by_user_id on
// activeID using COALESCE so only the first killer wins and subsequent kills
// return the winning kill metadata idempotently.
func (r *ActiveQueryLeaseRepository) RequestCancel(
	ctx context.Context,
	activeID string,
	killedByUserID uint64,
	now time.Time,
) (service.ActiveQueryCancelOutcome, error) {
	nowUTC := now.UTC()
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return service.ActiveQueryCancelOutcome{}, fmt.Errorf("begin request cancel tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var existingCancelAt sql.NullTime
	var existingKilledBy sql.NullInt64
	err = tx.QueryRowContext(ctx, `
		select cancel_requested_at, killed_by_user_id
		from active_query_leases
		where active_id = ?
		for update
	`, activeID).Scan(&existingCancelAt, &existingKilledBy)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ActiveQueryCancelOutcome{Found: false}, nil
		}
		return service.ActiveQueryCancelOutcome{}, fmt.Errorf("lock active query lease for cancel: %w", err)
	}

	if existingCancelAt.Valid {
		if err := tx.Commit(); err != nil {
			return service.ActiveQueryCancelOutcome{}, fmt.Errorf("commit idempotent cancel tx: %w", err)
		}
		var winningBy uint64
		if existingKilledBy.Valid && existingKilledBy.Int64 > 0 {
			winningBy = uint64(existingKilledBy.Int64)
		}
		return service.ActiveQueryCancelOutcome{
			Found:          true,
			FirstCancel:    false,
			KilledByUserID: winningBy,
			KilledAt:       existingCancelAt.Time.UTC(),
		}, nil
	}

	if _, err := tx.ExecContext(ctx, `
		update active_query_leases
		set cancel_requested_at = coalesce(cancel_requested_at, ?),
		    killed_by_user_id = coalesce(killed_by_user_id, ?)
		where active_id = ?
	`, nowUTC, killedByUserID, activeID); err != nil {
		return service.ActiveQueryCancelOutcome{}, fmt.Errorf("update active query lease cancel: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return service.ActiveQueryCancelOutcome{}, fmt.Errorf("commit request cancel tx: %w", err)
	}
	return service.ActiveQueryCancelOutcome{
		Found:          true,
		FirstCancel:    true,
		KilledByUserID: killedByUserID,
		KilledAt:       nowUTC,
	}, nil
}

// ListCancelRequestedForReplica returns cancellation signals targeting replicaID.
func (r *ActiveQueryLeaseRepository) ListCancelRequestedForReplica(ctx context.Context, replicaID string) ([]service.ActiveQueryCancelSignal, error) {
	rows, err := r.db.QueryContext(ctx, `
		select active_id, coalesce(killed_by_user_id, 0), cancel_requested_at
		from active_query_leases
		where replica_id = ? and cancel_requested_at is not null
	`, replicaID)
	if err != nil {
		return nil, fmt.Errorf("list cancel requested leases: %w", err)
	}
	defer rows.Close()

	signals := make([]service.ActiveQueryCancelSignal, 0)
	for rows.Next() {
		var sig service.ActiveQueryCancelSignal
		if err := rows.Scan(&sig.ActiveID, &sig.KilledByUserID, &sig.CancelRequestedAt); err != nil {
			return nil, fmt.Errorf("scan cancel requested lease: %w", err)
		}
		sig.CancelRequestedAt = sig.CancelRequestedAt.UTC()
		signals = append(signals, sig)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate cancel requested leases: %w", err)
	}
	return signals, nil
}

// PruneExpiredLeases deletes stale lease rows whose heartbeat_at < cutoff.
func (r *ActiveQueryLeaseRepository) PruneExpiredLeases(ctx context.Context, cutoff time.Time) error {
	if _, err := r.db.ExecContext(ctx, `delete from active_query_leases where heartbeat_at < ?`, cutoff.UTC()); err != nil {
		return fmt.Errorf("prune expired active query leases: %w", err)
	}
	return nil
}

type activeQueryLeaseScanner interface {
	Scan(dest ...any) error
}

func scanActiveQueryLease(s activeQueryLeaseScanner) (service.ActiveQueryLease, error) {
	var (
		lease             service.ActiveQueryLease
		actorType         string
		schema            sql.NullString
		actorUserID       sql.NullInt64
		actorEmail        sql.NullString
		actorMachineID    sql.NullInt64
		actorMachineName  sql.NullString
		ownerUserID       sql.NullInt64
		cancelRequestedAt sql.NullTime
		killedByUserID    sql.NullInt64
	)
	if err := s.Scan(
		&lease.ActiveID,
		&lease.ReplicaID,
		&lease.TargetResourceID,
		&lease.TargetDisplayName,
		&lease.Engine,
		&lease.Database,
		&schema,
		&actorType,
		&actorUserID,
		&actorEmail,
		&actorMachineID,
		&actorMachineName,
		&ownerUserID,
		&lease.StartedAt,
		&lease.HeartbeatAt,
		&cancelRequestedAt,
		&killedByUserID,
	); err != nil {
		return service.ActiveQueryLease{}, err
	}
	lease.ActorType = model.ActiveQueryActorType(actorType)
	lease.StartedAt = lease.StartedAt.UTC()
	lease.HeartbeatAt = lease.HeartbeatAt.UTC()
	if schema.Valid && schema.String != "" {
		v := schema.String
		lease.Schema = &v
	}
	if actorUserID.Valid && actorUserID.Int64 > 0 {
		v := uint64(actorUserID.Int64)
		lease.ActorUserID = &v
	}
	if actorEmail.Valid && actorEmail.String != "" {
		v := actorEmail.String
		lease.ActorEmail = &v
	}
	if actorMachineID.Valid && actorMachineID.Int64 > 0 {
		v := uint64(actorMachineID.Int64)
		lease.ActorMachinePrincipalID = &v
	}
	if actorMachineName.Valid && actorMachineName.String != "" {
		v := actorMachineName.String
		lease.ActorMachinePrincipalName = &v
	}
	if ownerUserID.Valid && ownerUserID.Int64 > 0 {
		v := uint64(ownerUserID.Int64)
		lease.OwnerUserID = &v
	}
	if cancelRequestedAt.Valid {
		t := cancelRequestedAt.Time.UTC()
		lease.CancelRequestedAt = &t
	}
	if killedByUserID.Valid && killedByUserID.Int64 > 0 {
		v := uint64(killedByUserID.Int64)
		lease.KilledByUserID = &v
	}
	return lease, nil
}

func nullableStringArg(p *string) any {
	if p == nil || *p == "" {
		return nil
	}
	return *p
}

func nullableUint64Arg(p *uint64) any {
	if p == nil || *p == 0 {
		return nil
	}
	return *p
}
