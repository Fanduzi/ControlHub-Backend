package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// OncallRepository persists team-owned civil-time on-call schedules, versioned
// rotation members ([W2-P0-2]), non-overlapping UTC overrides ([W2-P0-3]),
// and atomic operational audits.
type OncallRepository struct {
	db *sql.DB
}

// NewOncallRepository constructs a MySQL-backed OncallRepository.
func NewOncallRepository(db *sql.DB) *OncallRepository {
	return &OncallRepository{db: db}
}

func teamScopePredicate(ctx context.Context, col string) (string, []any, bool) {
	scope, ok := model.AccessScopeFromContext(ctx)
	if !ok || scope.Unrestricted {
		return "", nil, false
	}
	if len(scope.TeamIDs) == 0 {
		return "1 = 0", nil, true
	}
	args := make([]any, len(scope.TeamIDs))
	for i, id := range scope.TeamIDs {
		args[i] = id
	}
	return col + " in (" + buildInClause(len(scope.TeamIDs)) + ")", args, true
}

func (r *OncallRepository) ListOncallSchedules(ctx context.Context, teamID *uint64, now time.Time) ([]model.OncallSchedule, error) {
	var conds []string
	var args []any
	if pred, predArgs, restricted := teamScopePredicate(ctx, "s.team_id"); restricted {
		conds = append(conds, pred)
		args = append(args, predArgs...)
	}
	if teamID != nil && *teamID > 0 {
		conds = append(conds, "s.team_id = ?")
		args = append(args, *teamID)
	}
	whereClause := ""
	if len(conds) > 0 {
		whereClause = " where " + strings.Join(conds, " and ")
	}
	rows, err := r.db.QueryContext(ctx, `
		select s.id, s.team_id, coalesce(t.slug, ''), coalesce(t.name, ''),
		       s.name, s.timezone, date_format(s.rotation_start_date, '%Y-%m-%d'),
		       s.handoff_time, s.shift_length_days, s.active,
		       s.created_by, s.created_at, s.updated_at
		from oncall_schedules s
		left join teams t on t.id = s.team_id
	`+whereClause+`
		order by s.team_id asc, s.name asc, s.id asc
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list on-call schedules: %w", err)
	}
	defer rows.Close()

	items := make([]model.OncallSchedule, 0)
	ids := make([]uint64, 0)
	for rows.Next() {
		item, err := scanOncallSchedule(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
		ids = append(ids, item.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return items, nil
	}

	membersBySched, err := loadOncallMembersBatch(ctx, r.db, ids)
	if err != nil {
		return nil, err
	}
	nowUTC := now.UTC()
	for i := range items {
		all := membersBySched[items[i].ID]
		items[i].Members = service.MembersEffectiveAt(all, nowUTC)
		if items[i].Members == nil {
			items[i].Members = []model.OncallRotationMember{}
		}
		for _, m := range all {
			if m.EffectiveFrom.UTC().After(nowUTC) {
				items[i].PendingMembers = append(items[i].PendingMembers, m)
			}
		}
	}
	return items, nil
}

func (r *OncallRepository) GetOncallScheduleSnapshot(ctx context.Context, id uint64) (*service.OncallScheduleSnapshot, error) {
	query := `
		select s.id, s.team_id, coalesce(t.slug, ''), coalesce(t.name, ''),
		       s.name, s.timezone, date_format(s.rotation_start_date, '%Y-%m-%d'),
		       s.handoff_time, s.shift_length_days, s.active,
		       s.created_by, s.created_at, s.updated_at
		from oncall_schedules s
		left join teams t on t.id = s.team_id
		where s.id = ?
	`
	args := []any{id}
	if pred, predArgs, restricted := teamScopePredicate(ctx, "s.team_id"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	sched, err := scanOncallSchedule(r.db.QueryRowContext(ctx, query, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrOncallScheduleNotFound
		}
		return nil, err
	}
	membersBySched, err := loadOncallMembersBatch(ctx, r.db, []uint64{sched.ID})
	if err != nil {
		return nil, err
	}
	specVersions, err := loadOncallSpecVersions(ctx, r.db, sched.ID)
	if err != nil {
		return nil, err
	}
	overrides, err := loadOncallOverrides(ctx, r.db, sched.ID)
	if err != nil {
		return nil, err
	}
	return &service.OncallScheduleSnapshot{
		Schedule:     sched,
		SpecVersions: specVersions,
		AllMembers:   membersBySched[sched.ID],
		Overrides:    overrides,
	}, nil
}

func (r *OncallRepository) CreateOncallScheduleWithAudit(
	ctx context.Context,
	actorUserID uint64,
	req model.OncallScheduleCreateRequest,
	initialEffectiveFrom, now time.Time,
) (model.OncallSchedule, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.OncallSchedule{}, fmt.Errorf("begin create on-call schedule tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := ensureActiveTeamTx(ctx, tx, req.TeamID); err != nil {
		return model.OncallSchedule{}, err
	}
	if err := ensureActiveTeamMembersTx(ctx, tx, req.TeamID, req.MemberUserIDs); err != nil {
		return model.OncallSchedule{}, err
	}

	activeInt := 1
	if req.Active != nil && !*req.Active {
		activeInt = 0
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)
	effFrom := initialEffectiveFrom.UTC().Truncate(time.Microsecond)

	res, err := tx.ExecContext(ctx, `
		insert into oncall_schedules (
			team_id, name, timezone, rotation_start_date, handoff_time,
			shift_length_days, active, created_by, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, req.TeamID, req.Name, req.Timezone, req.RotationStartDate, req.HandoffTime,
		req.ShiftLengthDays, activeInt, actorUserID, nowUTC, nowUTC)
	if err != nil {
		if conflict := classifyOncallConflict(err); conflict != nil {
			return model.OncallSchedule{}, conflict
		}
		return model.OncallSchedule{}, fmt.Errorf("insert on-call schedule: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.OncallSchedule{}, err
	}
	scheduleID := uint64(id64)

	for pos, uid := range req.MemberUserIDs {
		if _, err := tx.ExecContext(ctx, `
			insert into oncall_rotation_members (schedule_id, position, user_id, effective_from, effective_to)
			values (?, ?, ?, ?, null)
		`, scheduleID, pos, uid, effFrom); err != nil {
			return model.OncallSchedule{}, fmt.Errorf("insert rotation member: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
		insert into oncall_schedule_spec_versions (
			schedule_id, timezone, rotation_start_date, handoff_time, shift_length_days,
			effective_from, effective_to, created_at
		) values (?, ?, ?, ?, ?, ?, null, ?)
	`, scheduleID, req.Timezone, req.RotationStartDate, req.HandoffTime, req.ShiftLengthDays, effFrom, nowUTC); err != nil {
		return model.OncallSchedule{}, fmt.Errorf("insert initial schedule spec version: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "oncallSchedule.id", Operation: model.AuditChangeAdd, After: scheduleID},
		{Field: "oncallSchedule.teamId", Operation: model.AuditChangeAdd, After: req.TeamID},
		{Field: "oncallSchedule.name", Operation: model.AuditChangeAdd, After: req.Name},
		{Field: "oncallSchedule.timezone", Operation: model.AuditChangeAdd, After: req.Timezone},
		{Field: "oncallSchedule.memberCount", Operation: model.AuditChangeAdd, After: len(req.MemberUserIDs)},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "oncall.schedule.created", changes); err != nil {
		return model.OncallSchedule{}, err
	}

	created, err := loadHydratedScheduleTx(ctx, tx, scheduleID, nowUTC)
	if err != nil {
		return model.OncallSchedule{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.OncallSchedule{}, fmt.Errorf("commit create on-call schedule tx: %w", err)
	}
	return created, nil
}

func (r *OncallRepository) UpdateOncallScheduleWithAudit(
	ctx context.Context,
	actorUserID, id uint64,
	req model.OncallScheduleUpdateRequest,
	cutoverAt *time.Time,
	now time.Time,
) (model.OncallSchedule, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.OncallSchedule{}, fmt.Errorf("begin update on-call schedule tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	curRow, err := lockScopedOncallScheduleTx(ctx, tx, id)
	if err != nil {
		return model.OncallSchedule{}, err
	}
	teamID := curRow.teamID
	prevName := curRow.name

	nowUTC := now.UTC().Truncate(time.Microsecond)
	setClauses := []string{"updated_at = ?"}
	args := []any{nowUTC}
	changes := []model.AuditChange{
		{Field: "oncallSchedule.id", Operation: model.AuditChangeUpdate, After: id},
	}

	nextTZ := curRow.timezone
	nextStart := curRow.rotationStartDate
	nextHandoff := curRow.handoffTime
	nextShiftDays := curRow.shiftLengthDays
	specChanged := false

	if req.Name != nil {
		setClauses = append(setClauses, "name = ?")
		args = append(args, *req.Name)
		changes = append(changes, model.AuditChange{Field: "oncallSchedule.name", Operation: model.AuditChangeUpdate, Before: prevName, After: *req.Name})
	}
	if req.Timezone != nil {
		setClauses = append(setClauses, "timezone = ?")
		args = append(args, *req.Timezone)
		nextTZ = *req.Timezone
		specChanged = true
		changes = append(changes, model.AuditChange{Field: "oncallSchedule.timezone", Operation: model.AuditChangeUpdate, After: *req.Timezone})
	}
	if req.RotationStartDate != nil {
		setClauses = append(setClauses, "rotation_start_date = ?")
		args = append(args, *req.RotationStartDate)
		nextStart = *req.RotationStartDate
		specChanged = true
		changes = append(changes, model.AuditChange{Field: "oncallSchedule.rotationStartDate", Operation: model.AuditChangeUpdate, After: *req.RotationStartDate})
	}
	if req.HandoffTime != nil {
		setClauses = append(setClauses, "handoff_time = ?")
		args = append(args, *req.HandoffTime)
		nextHandoff = *req.HandoffTime
		specChanged = true
		changes = append(changes, model.AuditChange{Field: "oncallSchedule.handoffTime", Operation: model.AuditChangeUpdate, After: *req.HandoffTime})
	}
	if req.ShiftLengthDays != nil {
		setClauses = append(setClauses, "shift_length_days = ?")
		args = append(args, *req.ShiftLengthDays)
		nextShiftDays = *req.ShiftLengthDays
		specChanged = true
		changes = append(changes, model.AuditChange{Field: "oncallSchedule.shiftLengthDays", Operation: model.AuditChangeUpdate, After: *req.ShiftLengthDays})
	}
	if req.Active != nil {
		activeInt := 0
		if *req.Active {
			activeInt = 1
		}
		setClauses = append(setClauses, "active = ?")
		args = append(args, activeInt)
		changes = append(changes, model.AuditChange{Field: "oncallSchedule.active", Operation: model.AuditChangeUpdate, After: *req.Active})
	}

	args = append(args, id)
	if _, err := tx.ExecContext(ctx, `update oncall_schedules set `+strings.Join(setClauses, ", ")+` where id = ?`, args...); err != nil {
		if conflict := classifyOncallConflict(err); conflict != nil {
			return model.OncallSchedule{}, conflict
		}
		return model.OncallSchedule{}, fmt.Errorf("update on-call schedule: %w", err)
	}

	// [W1-P0-12]: Version schedule civil-time spec edits at cutover so past shifts
	// and the active shift remain immutable until the next scheduled handoff.
	if specChanged {
		cutover := nowUTC
		if cutoverAt != nil && !cutoverAt.IsZero() {
			cutover = cutoverAt.UTC().Truncate(time.Microsecond)
		}
		if _, err := tx.ExecContext(ctx, `
			delete from oncall_schedule_spec_versions
			where schedule_id = ? and effective_from >= ?
		`, id, cutover); err != nil {
			return model.OncallSchedule{}, fmt.Errorf("clear pending future spec version: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			update oncall_schedule_spec_versions
			set effective_to = ?
			where schedule_id = ? and (effective_to is null or effective_to > ?)
		`, cutover, id, cutover); err != nil {
			return model.OncallSchedule{}, fmt.Errorf("close prior spec version: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			insert into oncall_schedule_spec_versions (
				schedule_id, timezone, rotation_start_date, handoff_time, shift_length_days,
				effective_from, effective_to, created_at
			) values (?, ?, ?, ?, ?, ?, null, ?)
		`, id, nextTZ, nextStart, nextHandoff, nextShiftDays, cutover, nowUTC); err != nil {
			return model.OncallSchedule{}, fmt.Errorf("insert versioned schedule spec: %w", err)
		}
		changes = append(changes, model.AuditChange{
			Field: "oncallSchedule.specVersionEffectiveFrom", Operation: model.AuditChangeUpdate, After: cutover.Format(time.RFC3339),
		})
	}

	// [W2-P0-2]: Version rotation member updates starting at next civil handoff so
	// historical timeline queries and the in-progress shift remain untouched!
	if req.MemberUserIDs != nil {
		if err := ensureActiveTeamMembersTx(ctx, tx, teamID, *req.MemberUserIDs); err != nil {
			return model.OncallSchedule{}, err
		}
		cutover := nowUTC
		if cutoverAt != nil && !cutoverAt.IsZero() {
			cutover = cutoverAt.UTC().Truncate(time.Microsecond)
		}
		// Replace any pending future version that hasn't started yet.
		if _, err := tx.ExecContext(ctx, `
			delete from oncall_rotation_members
			where schedule_id = ? and effective_from >= ?
		`, id, cutover); err != nil {
			return model.OncallSchedule{}, fmt.Errorf("clear pending future rotation version: %w", err)
		}
		// Close currently open version at cutover.
		if _, err := tx.ExecContext(ctx, `
			update oncall_rotation_members
			set effective_to = ?
			where schedule_id = ? and (effective_to is null or effective_to > ?)
		`, cutover, id, cutover); err != nil {
			return model.OncallSchedule{}, fmt.Errorf("close prior rotation version: %w", err)
		}
		for pos, uid := range *req.MemberUserIDs {
			if _, err := tx.ExecContext(ctx, `
				insert into oncall_rotation_members (schedule_id, position, user_id, effective_from, effective_to)
				values (?, ?, ?, ?, null)
			`, id, pos, uid, cutover); err != nil {
				return model.OncallSchedule{}, fmt.Errorf("insert versioned rotation member: %w", err)
			}
		}
		changes = append(changes,
			model.AuditChange{Field: "oncallSchedule.memberCount", Operation: model.AuditChangeUpdate, After: len(*req.MemberUserIDs)},
			model.AuditChange{Field: "oncallSchedule.memberVersionEffectiveFrom", Operation: model.AuditChangeUpdate, After: cutover.Format(time.RFC3339)},
		)
	}

	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "oncall.schedule.updated", changes); err != nil {
		return model.OncallSchedule{}, err
	}

	updated, err := loadHydratedScheduleTx(ctx, tx, id, nowUTC)
	if err != nil {
		return model.OncallSchedule{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.OncallSchedule{}, fmt.Errorf("commit update on-call schedule tx: %w", err)
	}
	return updated, nil
}

func (r *OncallRepository) DeleteOncallScheduleWithAudit(ctx context.Context, actorUserID, id uint64) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete on-call schedule tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	locked, err := lockScopedOncallScheduleTx(ctx, tx, id)
	if err != nil {
		return err
	}
	prevName := locked.name

	var refCount int
	if err := tx.QueryRowContext(ctx, `
		select count(*) from escalation_steps
		where target_type = 'oncall_schedule' and target_id = ?
	`, id).Scan(&refCount); err != nil {
		return fmt.Errorf("check escalation step references: %w", err)
	}
	if refCount > 0 {
		return service.ErrOncallScheduleInUse
	}

	if _, err := tx.ExecContext(ctx, `delete from oncall_schedules where id = ?`, id); err != nil {
		return fmt.Errorf("delete on-call schedule: %w", err)
	}
	changes := []model.AuditChange{
		{Field: "oncallSchedule.id", Operation: model.AuditChangeRemove, Before: id},
		{Field: "oncallSchedule.name", Operation: model.AuditChangeRemove, Before: prevName},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "oncall.schedule.deleted", changes); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateOncallOverrideWithAudit locks the schedule row FOR UPDATE, rejects
// overlapping half-open [starts_at, ends_at) windows with 409, enforces that
// the covering user is active and a member of the schedule's team ([W2-P0-3]),
// and records an atomic audit event.
func (r *OncallRepository) CreateOncallOverrideWithAudit(
	ctx context.Context,
	actorUserID, scheduleID uint64,
	req model.OncallOverrideCreateRequest,
	now time.Time,
) (model.OncallOverride, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.OncallOverride{}, fmt.Errorf("begin create on-call override tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	locked, err := lockScopedOncallScheduleTx(ctx, tx, scheduleID)
	if err != nil {
		return model.OncallOverride{}, err
	}
	teamID := locked.teamID
	if err := ensureActiveTeamMembersTx(ctx, tx, teamID, []uint64{req.UserID}); err != nil {
		return model.OncallOverride{}, err
	}

	var overlap int
	if err := tx.QueryRowContext(ctx, `
		select count(*) from oncall_overrides
		where schedule_id = ? and starts_at < ? and ends_at > ?
	`, scheduleID, req.EndsAt.UTC(), req.StartsAt.UTC()).Scan(&overlap); err != nil {
		return model.OncallOverride{}, fmt.Errorf("check on-call override overlap: %w", err)
	}
	if overlap > 0 {
		return model.OncallOverride{}, service.ErrOncallOverrideConflict
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	res, err := tx.ExecContext(ctx, `
		insert into oncall_overrides (schedule_id, user_id, starts_at, ends_at, reason, created_by, created_at)
		values (?, ?, ?, ?, ?, ?, ?)
	`, scheduleID, req.UserID, req.StartsAt.UTC(), req.EndsAt.UTC(), req.Reason, actorUserID, nowUTC)
	if err != nil {
		return model.OncallOverride{}, fmt.Errorf("insert on-call override: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.OncallOverride{}, err
	}
	overrideID := uint64(id64)

	changes := []model.AuditChange{
		{Field: "oncallOverride.id", Operation: model.AuditChangeAdd, After: overrideID},
		{Field: "oncallOverride.scheduleId", Operation: model.AuditChangeAdd, After: scheduleID},
		{Field: "oncallOverride.userId", Operation: model.AuditChangeAdd, After: req.UserID},
		{Field: "oncallOverride.startsAt", Operation: model.AuditChangeAdd, After: req.StartsAt.UTC().Format(time.RFC3339)},
		{Field: "oncallOverride.endsAt", Operation: model.AuditChangeAdd, After: req.EndsAt.UTC().Format(time.RFC3339)},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "oncall.override.created", changes); err != nil {
		return model.OncallOverride{}, err
	}

	created, err := scanOncallOverride(tx.QueryRowContext(ctx, `
		select o.id, o.schedule_id, o.user_id, coalesce(u.display_name, ''),
		       o.starts_at, o.ends_at, o.reason, o.created_by, o.created_at
		from oncall_overrides o
		left join users u on u.id = o.user_id
		where o.id = ?
	`, overrideID))
	if err != nil {
		return model.OncallOverride{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.OncallOverride{}, fmt.Errorf("commit create on-call override tx: %w", err)
	}
	return created, nil
}

func (r *OncallRepository) DeleteOncallOverrideWithAudit(ctx context.Context, actorUserID, scheduleID, overrideID uint64) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete on-call override tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := lockScopedOncallScheduleTx(ctx, tx, scheduleID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `delete from oncall_overrides where id = ? and schedule_id = ?`, overrideID, scheduleID)
	if err != nil {
		return fmt.Errorf("delete on-call override: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return service.ErrOncallOverrideNotFound
	}
	changes := []model.AuditChange{
		{Field: "oncallOverride.id", Operation: model.AuditChangeRemove, Before: overrideID},
		{Field: "oncallOverride.scheduleId", Operation: model.AuditChangeRemove, Before: scheduleID},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "oncall.override.deleted", changes); err != nil {
		return err
	}
	return tx.Commit()
}

type lockedOncallSchedule struct {
	teamID            uint64
	name              string
	timezone          string
	rotationStartDate string
	handoffTime       string
	shiftLengthDays   uint32
}

func lockScopedOncallScheduleTx(ctx context.Context, tx *sql.Tx, id uint64) (lockedOncallSchedule, error) {
	query := `select s.team_id, s.name, s.timezone, date_format(s.rotation_start_date, '%Y-%m-%d'), s.handoff_time, s.shift_length_days from oncall_schedules s where s.id = ?`
	args := []any{id}
	if pred, predArgs, restricted := teamScopePredicate(ctx, "s.team_id"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += " for update"
	var out lockedOncallSchedule
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&out.teamID, &out.name, &out.timezone, &out.rotationStartDate, &out.handoffTime, &out.shiftLengthDays); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return lockedOncallSchedule{}, service.ErrOncallScheduleNotFound
		}
		return lockedOncallSchedule{}, err
	}
	return out, nil
}

func ensureActiveTeamTx(ctx context.Context, tx *sql.Tx, teamID uint64) error {
	var archivedAt sql.NullTime
	if err := tx.QueryRowContext(ctx, `select archived_at from teams where id = ?`, teamID).Scan(&archivedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrTeamNotFound
		}
		return err
	}
	if archivedAt.Valid {
		return service.ErrTeamArchived
	}
	return nil
}

func ensureActiveTeamMembersTx(ctx context.Context, tx *sql.Tx, teamID uint64, userIDs []uint64) error {
	if len(userIDs) == 0 {
		return nil
	}
	args := make([]any, 0, len(userIDs)+1)
	args = append(args, teamID)
	for _, uid := range userIDs {
		args = append(args, uid)
	}
	rows, err := tx.QueryContext(ctx, `
		select u.id
		from users u
		join team_members tm on tm.user_id = u.id and tm.team_id = ?
		where u.is_active = 1 and u.id in (`+buildInClause(len(userIDs))+`)
	`, args...)
	if err != nil {
		return fmt.Errorf("validate team members: %w", err)
	}
	defer rows.Close()
	valid := make(map[uint64]struct{}, len(userIDs))
	for rows.Next() {
		var uid uint64
		if err := rows.Scan(&uid); err != nil {
			return err
		}
		valid[uid] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, uid := range userIDs {
		if _, ok := valid[uid]; !ok {
			return fmt.Errorf("%w: user %d must be an active member of team %d", service.ErrValidationFailed, uid, teamID)
		}
	}
	return nil
}

type sqlQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func loadOncallMembersBatch(ctx context.Context, q sqlQuerier, scheduleIDs []uint64) (map[uint64][]model.OncallRotationMember, error) {
	out := make(map[uint64][]model.OncallRotationMember, len(scheduleIDs))
	if len(scheduleIDs) == 0 {
		return out, nil
	}
	rows, err := q.QueryContext(ctx, `
		select m.id, m.schedule_id, m.position, m.user_id, coalesce(u.display_name, ''),
		       m.effective_from, m.effective_to
		from oncall_rotation_members m
		left join users u on u.id = m.user_id
		where m.schedule_id in (`+buildInClause(len(scheduleIDs))+`)
		order by m.schedule_id asc, m.effective_from asc, m.position asc, m.id asc
	`, uint64Args(scheduleIDs)...)
	if err != nil {
		return nil, fmt.Errorf("load on-call rotation members: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var item model.OncallRotationMember
		var effTo sql.NullTime
		if err := rows.Scan(&item.ID, &item.ScheduleID, &item.Position, &item.UserID, &item.DisplayName, &item.EffectiveFrom, &effTo); err != nil {
			return nil, err
		}
		item.EffectiveFrom = item.EffectiveFrom.UTC()
		item.EffectiveTo = nullTimeToPtr(effTo)
		out[item.ScheduleID] = append(out[item.ScheduleID], item)
	}
	return out, rows.Err()
}

func loadOncallSpecVersions(ctx context.Context, q sqlQuerier, scheduleID uint64) ([]model.OncallScheduleSpecVersion, error) {
	rows, err := q.QueryContext(ctx, `
		select id, schedule_id, timezone, date_format(rotation_start_date, '%Y-%m-%d'),
		       handoff_time, shift_length_days, effective_from, effective_to
		from oncall_schedule_spec_versions
		where schedule_id = ?
		order by effective_from asc, id asc
	`, scheduleID)
	if err != nil {
		return nil, fmt.Errorf("load on-call spec versions: %w", err)
	}
	defer rows.Close()
	out := make([]model.OncallScheduleSpecVersion, 0)
	for rows.Next() {
		var item model.OncallScheduleSpecVersion
		var effTo sql.NullTime
		if err := rows.Scan(
			&item.ID, &item.ScheduleID, &item.Timezone, &item.RotationStartDate,
			&item.HandoffTime, &item.ShiftLengthDays, &item.EffectiveFrom, &effTo,
		); err != nil {
			return nil, err
		}
		item.EffectiveFrom = item.EffectiveFrom.UTC()
		item.EffectiveTo = nullTimeToPtr(effTo)
		out = append(out, item)
	}
	return out, rows.Err()
}

func loadOncallOverrides(ctx context.Context, q sqlQuerier, scheduleID uint64) ([]model.OncallOverride, error) {
	rows, err := q.QueryContext(ctx, `
		select o.id, o.schedule_id, o.user_id, coalesce(u.display_name, ''),
		       o.starts_at, o.ends_at, o.reason, o.created_by, o.created_at
		from oncall_overrides o
		left join users u on u.id = o.user_id
		where o.schedule_id = ?
		order by o.starts_at asc, o.id asc
	`, scheduleID)
	if err != nil {
		return nil, fmt.Errorf("load on-call overrides: %w", err)
	}
	defer rows.Close()
	out := make([]model.OncallOverride, 0)
	for rows.Next() {
		item, err := scanOncallOverride(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func loadHydratedScheduleTx(ctx context.Context, tx *sql.Tx, scheduleID uint64, now time.Time) (model.OncallSchedule, error) {
	sched, err := scanOncallSchedule(tx.QueryRowContext(ctx, `
		select s.id, s.team_id, coalesce(t.slug, ''), coalesce(t.name, ''),
		       s.name, s.timezone, date_format(s.rotation_start_date, '%Y-%m-%d'),
		       s.handoff_time, s.shift_length_days, s.active,
		       s.created_by, s.created_at, s.updated_at
		from oncall_schedules s
		left join teams t on t.id = s.team_id
		where s.id = ?
	`, scheduleID))
	if err != nil {
		return model.OncallSchedule{}, err
	}
	membersMap, err := loadOncallMembersBatch(ctx, tx, []uint64{scheduleID})
	if err != nil {
		return model.OncallSchedule{}, err
	}
	overrides, err := loadOncallOverrides(ctx, tx, scheduleID)
	if err != nil {
		return model.OncallSchedule{}, err
	}
	all := membersMap[scheduleID]
	sched.Members = service.MembersEffectiveAt(all, now)
	if sched.Members == nil {
		sched.Members = []model.OncallRotationMember{}
	}
	for _, m := range all {
		if m.EffectiveFrom.UTC().After(now) {
			sched.PendingMembers = append(sched.PendingMembers, m)
		}
	}
	sched.Overrides = overrides
	return sched, nil
}

func scanOncallSchedule(s teamRowScanner) (model.OncallSchedule, error) {
	var item model.OncallSchedule
	var activeInt int
	if err := s.Scan(
		&item.ID, &item.TeamID, &item.TeamSlug, &item.TeamName,
		&item.Name, &item.Timezone, &item.RotationStartDate,
		&item.HandoffTime, &item.ShiftLengthDays, &activeInt,
		&item.CreatedBy, &item.CreatedAt, &item.UpdatedAt,
	); err != nil {
		return model.OncallSchedule{}, err
	}
	item.Active = activeInt != 0
	item.CreatedAt = item.CreatedAt.UTC()
	item.UpdatedAt = item.UpdatedAt.UTC()
	item.Members = []model.OncallRotationMember{}
	return item, nil
}

func scanOncallOverride(s teamRowScanner) (model.OncallOverride, error) {
	var item model.OncallOverride
	if err := s.Scan(
		&item.ID, &item.ScheduleID, &item.UserID, &item.DisplayName,
		&item.StartsAt, &item.EndsAt, &item.Reason, &item.CreatedBy, &item.CreatedAt,
	); err != nil {
		return model.OncallOverride{}, err
	}
	item.StartsAt = item.StartsAt.UTC()
	item.EndsAt = item.EndsAt.UTC()
	item.CreatedAt = item.CreatedAt.UTC()
	return item, nil
}

func classifyOncallConflict(err error) error {
	var me *mysqldriver.MySQLError
	if !errors.As(err, &me) || me.Number != 1062 {
		return nil
	}
	if strings.Contains(me.Message, "uk_oncall_schedules_team_name") {
		return service.ErrOncallScheduleConflict
	}
	return service.ErrConflict
}

var _ service.OncallRepository = (*OncallRepository)(nil)
