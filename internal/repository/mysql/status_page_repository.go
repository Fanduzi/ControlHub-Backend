package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// StatusPageRepository persists admin-curated status_page_components,
// scoped curated incident_status_updates, and computes the strictly redacted
// authenticated company status overview (ADR-8 / W2-P0-1..W2-P0-3).
type StatusPageRepository struct {
	db *sql.DB
}

// NewStatusPageRepository constructs a MySQL-backed StatusPageRepository.
func NewStatusPageRepository(db *sql.DB) *StatusPageRepository {
	return &StatusPageRepository{db: db}
}

const statusPageComponentSelectCols = `
	c.id, c.resource_id, r.name, e.slug, e.tier,
	c.display_name, c.component_group, c.description, c.display_order, c.is_published,
	c.created_by_user_id, c.updated_by_user_id,
	date_format(c.created_at, '%Y-%m-%d %H:%i:%s.%f'),
	date_format(c.updated_at, '%Y-%m-%d %H:%i:%s.%f')
`

const statusPageComponentFrom = `
	from status_page_components c
	join resources r on r.id = c.resource_id
	join environments e on e.id = r.environment_id
`

func scanStatusPageComponent(s interface{ Scan(dest ...any) error }) (model.StatusPageComponent, error) {
	var (
		item       model.StatusPageComponent
		pubInt     int
		updatedBy  sql.Null[uint64]
		createdRaw string
		updatedRaw string
	)
	if err := s.Scan(
		&item.ID, &item.ResourceID, &item.ResourceName, &item.EnvironmentSlug, &item.EnvironmentTier,
		&item.DisplayName, &item.ComponentGroup, &item.Description, &item.DisplayOrder, &pubInt,
		&item.CreatedByUserID, &updatedBy, &createdRaw, &updatedRaw,
	); err != nil {
		return model.StatusPageComponent{}, err
	}
	var err error
	if item.CreatedAt, err = parseMySQLUTCString(createdRaw); err != nil {
		return model.StatusPageComponent{}, err
	}
	if item.UpdatedAt, err = parseMySQLUTCString(updatedRaw); err != nil {
		return model.StatusPageComponent{}, err
	}
	item.IsPublished = pubInt != 0
	item.UpdatedByUserID = nullUint64ToPtr(updatedBy)
	return item, nil
}

// ListStatusPageComponents returns all admin-curated status page components.
func (r *StatusPageRepository) ListStatusPageComponents(ctx context.Context) ([]model.StatusPageComponent, error) {
	rows, err := r.db.QueryContext(ctx, `
		select `+statusPageComponentSelectCols+statusPageComponentFrom+`
		order by c.display_order asc, c.id asc
		limit ?
	`, model.MaxStatusPageComponents)
	if err != nil {
		return nil, fmt.Errorf("list status page components: %w", err)
	}
	defer rows.Close()

	items := make([]model.StatusPageComponent, 0)
	for rows.Next() {
		item, scanErr := scanStatusPageComponent(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// CreateStatusPageComponentWithAudit validates that resourceId refers to an
// active non-archived service CI, inserts into status_page_components, and
// writes an atomic status_component.created audit event.
func (r *StatusPageRepository) CreateStatusPageComponentWithAudit(
	ctx context.Context,
	actorUserID uint64,
	req model.StatusPageComponentCreateRequest,
) (model.StatusPageComponent, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.StatusPageComponent{}, fmt.Errorf("begin create status component tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var currentCount int
	if err := tx.QueryRowContext(ctx, `select count(*) from status_page_components for update`).Scan(&currentCount); err != nil {
		return model.StatusPageComponent{}, fmt.Errorf("count status components for cap: %w", err)
	}
	if currentCount >= model.MaxStatusPageComponents {
		return model.StatusPageComponent{}, fmt.Errorf("%w: workspace limit of %d status page components reached", service.ErrStatusComponentConflict, model.MaxStatusPageComponents)
	}

	var resType string
	if err := tx.QueryRowContext(ctx, `
		select resource_type
		from resources
		where id = ? and archived_at is null
		for share
	`, req.ResourceID).Scan(&resType); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.StatusPageComponent{}, service.ErrResourceNotFound
		}
		return model.StatusPageComponent{}, fmt.Errorf("load resource %d for status component: %w", req.ResourceID, err)
	}
	if resType != string(model.ResourceTypeService) {
		return model.StatusPageComponent{}, fmt.Errorf("%w: status page component resourceId must reference an active service CI", service.ErrValidationFailed)
	}

	group := model.DefaultStatusComponentGroup
	if req.ComponentGroup != nil {
		group = *req.ComponentGroup
	}
	desc := ""
	if req.Description != nil {
		desc = *req.Description
	}
	order := 0
	if req.DisplayOrder != nil {
		order = *req.DisplayOrder
	}
	isPublished := true
	if req.IsPublished != nil {
		isPublished = *req.IsPublished
	}

	res, err := tx.ExecContext(ctx, `
		insert into status_page_components (
			resource_id, display_name, component_group, description, display_order,
			is_published, created_by_user_id, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, ?, utc_timestamp(6), utc_timestamp(6))
	`, req.ResourceID, req.DisplayName, group, desc, order, boolToTinyInt(isPublished), actorUserID)
	if err != nil {
		if isMySQLDuplicateKey(err) {
			return model.StatusPageComponent{}, service.ErrStatusComponentConflict
		}
		return model.StatusPageComponent{}, fmt.Errorf("insert status page component: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.StatusPageComponent{}, err
	}
	compID := uint64(id64)

	resIDCopy := req.ResourceID
	changes := []model.AuditChange{
		{Field: "statusComponent.id", Operation: model.AuditChangeAdd, After: compID},
		{Field: "statusComponent.resourceId", Operation: model.AuditChangeAdd, After: req.ResourceID},
		{Field: "statusComponent.displayName", Operation: model.AuditChangeAdd, After: req.DisplayName},
		{Field: "statusComponent.componentGroup", Operation: model.AuditChangeAdd, After: group},
		{Field: "statusComponent.displayOrder", Operation: model.AuditChangeAdd, After: order},
		{Field: "statusComponent.isPublished", Operation: model.AuditChangeAdd, After: isPublished},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, &resIDCopy, "status_component.created", changes); err != nil {
		return model.StatusPageComponent{}, err
	}

	created, err := scanStatusPageComponent(tx.QueryRowContext(ctx, `
		select `+statusPageComponentSelectCols+statusPageComponentFrom+`
		where c.id = ?
	`, compID))
	if err != nil {
		return model.StatusPageComponent{}, fmt.Errorf("reload created status component: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return model.StatusPageComponent{}, fmt.Errorf("commit create status component tx: %w", err)
	}
	return created, nil
}

// UpdateStatusPageComponentWithAudit updates curated fields and publish state
// of one status page component with an atomic status_component.updated audit.
func (r *StatusPageRepository) UpdateStatusPageComponentWithAudit(
	ctx context.Context,
	actorUserID, id uint64,
	req model.StatusPageComponentPatchRequest,
) (model.StatusPageComponent, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.StatusPageComponent{}, fmt.Errorf("begin update status component tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanStatusPageComponent(tx.QueryRowContext(ctx, `
		select `+statusPageComponentSelectCols+statusPageComponentFrom+`
		where c.id = ?
		for update of c
	`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.StatusPageComponent{}, service.ErrStatusComponentNotFound
		}
		return model.StatusPageComponent{}, fmt.Errorf("lock status component %d: %w", id, err)
	}

	nextPublished := cur.IsPublished
	if req.IsPublished != nil {
		nextPublished = *req.IsPublished
	}
	if nextPublished {
		var (
			resType    string
			archivedAt sql.NullTime
		)
		if err := tx.QueryRowContext(ctx, `
			select resource_type, archived_at
			from resources
			where id = ?
			for share
		`, cur.ResourceID).Scan(&resType, &archivedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return model.StatusPageComponent{}, fmt.Errorf("%w: status page component resource no longer exists", service.ErrValidationFailed)
			}
			return model.StatusPageComponent{}, fmt.Errorf("verify status component resource %d: %w", cur.ResourceID, err)
		}
		if archivedAt.Valid {
			return model.StatusPageComponent{}, fmt.Errorf("%w: cannot publish a status page component for an archived service (unpublish or delete it instead)", service.ErrValidationFailed)
		}
		if resType != string(model.ResourceTypeService) {
			return model.StatusPageComponent{}, fmt.Errorf("%w: status page component resourceId must reference an active service CI", service.ErrValidationFailed)
		}
	}

	setClauses := []string{"updated_by_user_id = ?", "updated_at = utc_timestamp(6)"}
	args := []any{actorUserID}
	changes := []model.AuditChange{
		{Field: "statusComponent.id", Operation: model.AuditChangeUpdate, After: id},
	}
	if req.DisplayName != nil {
		setClauses = append(setClauses, "display_name = ?")
		args = append(args, *req.DisplayName)
		changes = append(changes, model.AuditChange{Field: "statusComponent.displayName", Operation: model.AuditChangeUpdate, Before: cur.DisplayName, After: *req.DisplayName})
	}
	if req.ComponentGroup != nil {
		setClauses = append(setClauses, "component_group = ?")
		args = append(args, *req.ComponentGroup)
		changes = append(changes, model.AuditChange{Field: "statusComponent.componentGroup", Operation: model.AuditChangeUpdate, Before: cur.ComponentGroup, After: *req.ComponentGroup})
	}
	if req.Description != nil {
		setClauses = append(setClauses, "description = ?")
		args = append(args, *req.Description)
		changes = append(changes, model.AuditChange{Field: "statusComponent.description", Operation: model.AuditChangeUpdate, Before: cur.Description, After: *req.Description})
	}
	if req.DisplayOrder != nil {
		setClauses = append(setClauses, "display_order = ?")
		args = append(args, *req.DisplayOrder)
		changes = append(changes, model.AuditChange{Field: "statusComponent.displayOrder", Operation: model.AuditChangeUpdate, Before: cur.DisplayOrder, After: *req.DisplayOrder})
	}
	if req.IsPublished != nil {
		setClauses = append(setClauses, "is_published = ?")
		args = append(args, boolToTinyInt(*req.IsPublished))
		changes = append(changes, model.AuditChange{Field: "statusComponent.isPublished", Operation: model.AuditChangeUpdate, Before: cur.IsPublished, After: *req.IsPublished})
	}

	args = append(args, id)
	if _, err := tx.ExecContext(ctx, `update status_page_components set `+strings.Join(setClauses, ", ")+` where id = ?`, args...); err != nil {
		return model.StatusPageComponent{}, fmt.Errorf("update status component %d: %w", id, err)
	}

	resIDCopy := cur.ResourceID
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, &resIDCopy, "status_component.updated", changes); err != nil {
		return model.StatusPageComponent{}, err
	}

	updated, err := scanStatusPageComponent(tx.QueryRowContext(ctx, `
		select `+statusPageComponentSelectCols+statusPageComponentFrom+`
		where c.id = ?
	`, id))
	if err != nil {
		return model.StatusPageComponent{}, fmt.Errorf("reload updated status component: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return model.StatusPageComponent{}, fmt.Errorf("commit update status component tx: %w", err)
	}
	return updated, nil
}

// DeleteStatusPageComponentWithAudit removes one status page component with an
// atomic status_component.deleted audit event.
func (r *StatusPageRepository) DeleteStatusPageComponentWithAudit(ctx context.Context, actorUserID, id uint64) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin delete status component tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanStatusPageComponent(tx.QueryRowContext(ctx, `
		select `+statusPageComponentSelectCols+statusPageComponentFrom+`
		where c.id = ?
		for update of c
	`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrStatusComponentNotFound
		}
		return fmt.Errorf("lock status component %d for delete: %w", id, err)
	}

	if _, err := tx.ExecContext(ctx, `delete from status_page_components where id = ?`, id); err != nil {
		return fmt.Errorf("delete status component %d: %w", id, err)
	}

	resIDCopy := cur.ResourceID
	changes := []model.AuditChange{
		{Field: "statusComponent.id", Operation: model.AuditChangeRemove, Before: id},
		{Field: "statusComponent.resourceId", Operation: model.AuditChangeRemove, Before: cur.ResourceID},
		{Field: "statusComponent.displayName", Operation: model.AuditChangeRemove, Before: cur.DisplayName},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, &resIDCopy, "status_component.deleted", changes); err != nil {
		return err
	}
	return tx.Commit()
}

const incidentStatusUpdateSelectCols = `
	u.id, u.incident_id, u.status_phase, u.impact_level, u.headline, u.message,
	u.is_published, u.author_user_id, au.display_name, u.updated_by_user_id,
	date_format(u.created_at, '%Y-%m-%d %H:%i:%s.%f'),
	date_format(u.updated_at, '%Y-%m-%d %H:%i:%s.%f')
`

const incidentStatusUpdateFrom = `
	from incident_status_updates u
	left join users au on au.id = u.author_user_id
`

func scanIncidentStatusUpdate(s interface{ Scan(dest ...any) error }) (model.IncidentStatusUpdate, error) {
	var (
		item       model.IncidentStatusUpdate
		pubInt     int
		authorName sql.NullString
		updatedBy  sql.Null[uint64]
		createdRaw string
		updatedRaw string
	)
	if err := s.Scan(
		&item.ID, &item.IncidentID, &item.StatusPhase, &item.ImpactLevel,
		&item.Headline, &item.Message, &pubInt, &item.AuthorUserID,
		&authorName, &updatedBy, &createdRaw, &updatedRaw,
	); err != nil {
		return model.IncidentStatusUpdate{}, err
	}
	var err error
	if item.CreatedAt, err = parseMySQLUTCString(createdRaw); err != nil {
		return model.IncidentStatusUpdate{}, err
	}
	if item.UpdatedAt, err = parseMySQLUTCString(updatedRaw); err != nil {
		return model.IncidentStatusUpdate{}, err
	}
	item.IsPublished = pubInt != 0
	item.AuthorDisplayName = nullStringToPtr(authorName)
	item.UpdatedByUserID = nullUint64ToPtr(updatedBy)
	return item, nil
}

// ListIncidentStatusUpdates lists curated stakeholder updates for an incident
// within the caller's live AccessScope (404 incident_not_found out-of-scope).
// Strictly projects author display_name only — NEVER user emails.
func (r *StatusPageRepository) ListIncidentStatusUpdates(ctx context.Context, incidentID uint64) ([]model.IncidentStatusUpdate, error) {
	checkQuery := `select i.id from incidents i where i.id = ?`
	checkArgs := []any{incidentID}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "i.scope_environment_id", "i.scope_owner_id", "i.owning_team_id"); restricted {
		checkQuery += " and (" + pred + ")"
		checkArgs = append(checkArgs, predArgs...)
	}
	var foundID uint64
	if err := r.db.QueryRowContext(ctx, checkQuery, checkArgs...).Scan(&foundID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrIncidentNotFound
		}
		return nil, fmt.Errorf("check incident scope for status updates %d: %w", incidentID, err)
	}

	rows, err := r.db.QueryContext(ctx, `
		select `+incidentStatusUpdateSelectCols+incidentStatusUpdateFrom+`
		where u.incident_id = ?
		order by u.created_at desc, u.id desc
		limit ?
	`, incidentID, model.MaxIncidentStatusUpdates)
	if err != nil {
		return nil, fmt.Errorf("list incident status updates: %w", err)
	}
	defer rows.Close()

	items := make([]model.IncidentStatusUpdate, 0)
	for rows.Next() {
		item, scanErr := scanIncidentStatusUpdate(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// CreateIncidentStatusUpdateWithAudit creates one curated stakeholder update
// on an in-scope incident with atomic incident_timeline_events and audit_events.
func (r *StatusPageRepository) CreateIncidentStatusUpdateWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	incidentID uint64,
	req model.IncidentStatusUpdateCreateRequest,
) (model.IncidentStatusUpdate, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.IncidentStatusUpdate{}, fmt.Errorf("begin create incident status update tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	locked, err := lockScopedIncidentTx(ctx, tx, incidentID)
	if err != nil {
		return model.IncidentStatusUpdate{}, err
	}
	nowUTC, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.IncidentStatusUpdate{}, err
	}
	nowUTCStr := formatMySQLUTC(nowUTC)
	isPublished := true
	if req.IsPublished != nil {
		isPublished = *req.IsPublished
	}
	// Security P0-1 / P1-1: Publishing a workspace-wide (resource_id IS NULL)
	// status update is strictly restricted to unrestricted Global Admins at
	// write time; resource-bound updates only appear on /status/overview when
	// their bound service CI has a published status_page_component.
	if locked.ResourceID == nil && isPublished && !service.IsGlobalAdminStatusPageActor(ctx, actor) {
		return model.IncidentStatusUpdate{}, service.ErrQueryCredentialForbidden
	}

	res, err := tx.ExecContext(ctx, `
		insert into incident_status_updates (
			incident_id, status_phase, impact_level, headline, message,
			is_published, author_user_id, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, locked.ID, req.StatusPhase, req.ImpactLevel, req.Headline, req.Message,
		boolToTinyInt(isPublished), actor.ID, nowUTCStr, nowUTCStr)
	if err != nil {
		return model.IncidentStatusUpdate{}, fmt.Errorf("insert incident status update: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.IncidentStatusUpdate{}, err
	}
	updateID := uint64(id64)

	metaJSON, _ := json.Marshal(map[string]any{
		"statusUpdateId": updateID,
		"statusPhase":    req.StatusPhase,
		"impactLevel":    req.ImpactLevel,
		"isPublished":    isPublished,
	})
	timelineVerb := "Drafted"
	if isPublished {
		timelineVerb = "Published"
	}
	timelineMsg := fmt.Sprintf("%s stakeholder status update [%s/%s]: %s", timelineVerb, req.StatusPhase, req.ImpactLevel, req.Headline)
	actorPtr := &actor.ID
	if err := insertIncidentTimelineTx(ctx, tx, locked.ID, model.IncidentTimelineStatusUpdatePosted, actorPtr, timelineMsg, string(metaJSON), nowUTC); err != nil {
		return model.IncidentStatusUpdate{}, err
	}

	changes := []model.AuditChange{
		{Field: "incident.id", Operation: model.AuditChangeUpdate, After: locked.ID},
		{Field: "incidentStatusUpdate.id", Operation: model.AuditChangeAdd, After: updateID},
		{Field: "incidentStatusUpdate.statusPhase", Operation: model.AuditChangeAdd, After: req.StatusPhase},
		{Field: "incidentStatusUpdate.impactLevel", Operation: model.AuditChangeAdd, After: req.ImpactLevel},
		{Field: "incidentStatusUpdate.isPublished", Operation: model.AuditChangeAdd, After: isPublished},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, locked.ResourceID, "incident.status_update_created", changes); err != nil {
		return model.IncidentStatusUpdate{}, err
	}

	created, err := scanIncidentStatusUpdate(tx.QueryRowContext(ctx, `
		select `+incidentStatusUpdateSelectCols+incidentStatusUpdateFrom+`
		where u.id = ?
	`, updateID))
	if err != nil {
		return model.IncidentStatusUpdate{}, fmt.Errorf("reload created incident status update: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return model.IncidentStatusUpdate{}, fmt.Errorf("commit create incident status update tx: %w", err)
	}
	return created, nil
}

// UpdateIncidentStatusUpdateWithAudit edits or retracts (isPublished: false)
// one stakeholder update on an in-scope incident with atomic timeline + audit.
func (r *StatusPageRepository) UpdateIncidentStatusUpdateWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	incidentID, updateID uint64,
	req model.IncidentStatusUpdatePatchRequest,
) (model.IncidentStatusUpdate, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.IncidentStatusUpdate{}, fmt.Errorf("begin update incident status update tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	locked, err := lockScopedIncidentTx(ctx, tx, incidentID)
	if err != nil {
		return model.IncidentStatusUpdate{}, err
	}
	cur, err := scanIncidentStatusUpdate(tx.QueryRowContext(ctx, `
		select `+incidentStatusUpdateSelectCols+incidentStatusUpdateFrom+`
		where u.id = ? and u.incident_id = ?
		for update of u
	`, updateID, locked.ID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.IncidentStatusUpdate{}, service.ErrStatusUpdateNotFound
		}
		return model.IncidentStatusUpdate{}, fmt.Errorf("lock incident status update %d: %w", updateID, err)
	}
	nowUTC, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.IncidentStatusUpdate{}, err
	}
	nowUTCStr := formatMySQLUTC(nowUTC)

	nextPhase := cur.StatusPhase
	nextImpact := cur.ImpactLevel
	nextHeadline := cur.Headline
	nextPublished := cur.IsPublished
	if req.IsPublished != nil {
		nextPublished = *req.IsPublished
	}
	// Security P0-1: Prevent non-global-admins (editors or scoped admins) from
	// publishing, editing, or retracting published workspace-wide
	// (resource_id IS NULL) status updates or hijacking admin drafts.
	if locked.ResourceID == nil && (cur.IsPublished || nextPublished) && !service.IsGlobalAdminStatusPageActor(ctx, actor) {
		return model.IncidentStatusUpdate{}, service.ErrQueryCredentialForbidden
	}

	setClauses := []string{"updated_by_user_id = ?", "updated_at = ?"}
	args := []any{actor.ID, nowUTCStr}
	changes := []model.AuditChange{
		{Field: "incident.id", Operation: model.AuditChangeUpdate, After: locked.ID},
		{Field: "incidentStatusUpdate.id", Operation: model.AuditChangeUpdate, After: cur.ID},
	}
	if req.StatusPhase != nil {
		nextPhase = *req.StatusPhase
		setClauses = append(setClauses, "status_phase = ?")
		args = append(args, nextPhase)
		changes = append(changes, model.AuditChange{Field: "incidentStatusUpdate.statusPhase", Operation: model.AuditChangeUpdate, Before: cur.StatusPhase, After: nextPhase})
	}
	if req.ImpactLevel != nil {
		nextImpact = *req.ImpactLevel
		setClauses = append(setClauses, "impact_level = ?")
		args = append(args, nextImpact)
		changes = append(changes, model.AuditChange{Field: "incidentStatusUpdate.impactLevel", Operation: model.AuditChangeUpdate, Before: cur.ImpactLevel, After: nextImpact})
	}
	if req.Headline != nil {
		nextHeadline = *req.Headline
		setClauses = append(setClauses, "headline = ?")
		args = append(args, nextHeadline)
		changes = append(changes, model.AuditChange{Field: "incidentStatusUpdate.headline", Operation: model.AuditChangeUpdate, Before: cur.Headline, After: nextHeadline})
	}
	if req.Message != nil {
		setClauses = append(setClauses, "message = ?")
		args = append(args, *req.Message)
		changes = append(changes, model.AuditChange{Field: "incidentStatusUpdate.message", Operation: model.AuditChangeUpdate, After: "updated"})
	}
	if req.IsPublished != nil {
		nextPublished = *req.IsPublished
		setClauses = append(setClauses, "is_published = ?")
		args = append(args, boolToTinyInt(nextPublished))
		changes = append(changes, model.AuditChange{Field: "incidentStatusUpdate.isPublished", Operation: model.AuditChangeUpdate, Before: cur.IsPublished, After: nextPublished})
	}

	args = append(args, cur.ID, locked.ID)
	if _, err := tx.ExecContext(ctx, `update incident_status_updates set `+strings.Join(setClauses, ", ")+` where id = ? and incident_id = ?`, args...); err != nil {
		return model.IncidentStatusUpdate{}, fmt.Errorf("update incident status update %d: %w", cur.ID, err)
	}

	metaJSON, _ := json.Marshal(map[string]any{
		"statusUpdateId": cur.ID,
		"statusPhase":    nextPhase,
		"impactLevel":    nextImpact,
		"isPublished":    nextPublished,
	})
	timelineAction := "Updated"
	if cur.IsPublished && !nextPublished {
		timelineAction = "Retracted"
	} else if !cur.IsPublished && nextPublished {
		timelineAction = "Published"
	}
	timelineMsg := fmt.Sprintf("%s stakeholder status update #%d [%s/%s]: %s", timelineAction, cur.ID, nextPhase, nextImpact, nextHeadline)
	actorPtr := &actor.ID
	if err := insertIncidentTimelineTx(ctx, tx, locked.ID, model.IncidentTimelineStatusUpdateUpdated, actorPtr, timelineMsg, string(metaJSON), nowUTC); err != nil {
		return model.IncidentStatusUpdate{}, err
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, locked.ResourceID, "incident.status_update_updated", changes); err != nil {
		return model.IncidentStatusUpdate{}, err
	}

	updated, err := scanIncidentStatusUpdate(tx.QueryRowContext(ctx, `
		select `+incidentStatusUpdateSelectCols+incidentStatusUpdateFrom+`
		where u.id = ?
	`, cur.ID))
	if err != nil {
		return model.IncidentStatusUpdate{}, fmt.Errorf("reload updated incident status update: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return model.IncidentStatusUpdate{}, fmt.Errorf("commit update incident status update tx: %w", err)
	}
	return updated, nil
}

var _ service.StatusPageRepository = (*StatusPageRepository)(nil)
