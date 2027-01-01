// Package service provides tests for QuerySavedStatementService.
package service

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

// fakeSavedStatementReader implements QuerySavedStatementReader for testing.
type fakeSavedStatementReader struct {
	listResp  model.QuerySavedStatementListResponse
	listErr   error
	listQuery model.QuerySavedStatementListQuery
	getResp   model.QuerySavedStatement
	getErr    error
	// getHook, when set, runs inside GetByID before the response returns —
	// the seam for caller-mutation fault injection ahead of typed value
	// validation in saved-statement execution.
	getHook func()
}

func (f *fakeSavedStatementReader) ListVisible(_ context.Context, q model.QuerySavedStatementListQuery) (model.QuerySavedStatementListResponse, error) {
	f.listQuery = q
	return f.listResp, f.listErr
}

func (f *fakeSavedStatementReader) GetByID(_ context.Context, _, _ uint64) (model.QuerySavedStatement, error) {
	if f.getHook != nil {
		f.getHook()
	}
	return f.getResp, f.getErr
}

// fakeSavedStatementWriter implements QuerySavedStatementWriter for testing.
type fakeSavedStatementWriter struct {
	createResp   model.QuerySavedStatement
	createErr    error
	createReq    model.QuerySavedStatementCreateRequest
	updateErr    error
	updateReq    model.QuerySavedStatementUpdateRequest
	updateCalled bool
	deleteErr    error
	deleteCalled bool
}

func (f *fakeSavedStatementWriter) CreateWithAudit(_ context.Context, _, _ uint64, req model.QuerySavedStatementCreateRequest) (model.QuerySavedStatement, error) {
	f.createReq = req
	return f.createResp, f.createErr
}

func (f *fakeSavedStatementWriter) UpdateWithAudit(_ context.Context, _, _, _ uint64, req model.QuerySavedStatementUpdateRequest, _ bool) error {
	f.updateCalled = true
	f.updateReq = req
	return f.updateErr
}

func (f *fakeSavedStatementWriter) DeleteWithAudit(_ context.Context, _, _, _ uint64, _ bool) error {
	f.deleteCalled = true
	return f.deleteErr
}

// fakeSavedStatementGuard implements SavedStatementGuard for testing.
type fakeSavedStatementGuard struct {
	err error
}

func (f *fakeSavedStatementGuard) GuardSavedStatement(statement string) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return statement, nil
}

func TestQuerySavedStatementServiceList(t *testing.T) {
	t.Run("returns canManageSharedTemplates true for admin", func(t *testing.T) {
		// Given: an admin actor and a target with saved statements.
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{
				listResp: model.QuerySavedStatementListResponse{
					Items: []model.QuerySavedStatement{{ID: 1}},
				},
			},
			&fakeSavedStatementWriter{},
			fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 22}}},
			&fakeSavedStatementGuard{},
		)

		// When: admin lists saved statements.
		actor := AuthenticatedUser{ID: 1, Role: "admin"}
		resp, err := svc.List(context.Background(), actor, 22, "", "", 1, 20)

		// Then: CanManageSharedTemplates is true.
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !resp.CanManageSharedTemplates {
			t.Error("expected CanManageSharedTemplates true for admin")
		}
	})

	t.Run("returns canManageSharedTemplates false for non-admin", func(t *testing.T) {
		// Given: a non-admin actor and a target.
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{
				listResp: model.QuerySavedStatementListResponse{},
			},
			&fakeSavedStatementWriter{},
			fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 22}}},
			&fakeSavedStatementGuard{},
		)

		// When: editor lists saved statements.
		actor := AuthenticatedUser{ID: 1, Role: "editor"}
		resp, err := svc.List(context.Background(), actor, 22, "", "", 1, 20)

		// Then: CanManageSharedTemplates is false.
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp.CanManageSharedTemplates {
			t.Error("expected CanManageSharedTemplates false for non-admin")
		}
	})

	t.Run("returns error for missing target", func(t *testing.T) {
		// Given: a target that does not exist.
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{},
			&fakeSavedStatementWriter{},
			fakeTargetRepo{targets: nil},
			&fakeSavedStatementGuard{},
		)

		// When: listing saved statements for a nonexistent target.
		actor := AuthenticatedUser{ID: 1, Role: "editor"}
		_, err := svc.List(context.Background(), actor, 999, "", "", 1, 20)

		// Then: ErrQueryTargetNotFound is returned.
		if !errors.Is(err, ErrQueryTargetNotFound) {
			t.Errorf("expected ErrQueryTargetNotFound, got %v", err)
		}
	})

	t.Run("passes the composite database scope through to the reader", func(t *testing.T) {
		// Given: a PG target and a database-scoped list request.
		reader := &fakeSavedStatementReader{}
		svc := NewQuerySavedStatementService(
			reader,
			&fakeSavedStatementWriter{},
			fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 22, ConnectionContext: model.QueryTargetConnectionContext{Engine: "postgresql"}}}},
			&fakeSavedStatementGuard{},
		)

		// When: listing with ?database=db_a.
		actor := AuthenticatedUser{ID: 1, Role: "editor"}
		_, err := svc.List(context.Background(), actor, 22, "", "db_a", 1, 20)

		// Then: the scope reaches the repository filter unchanged — no
		// eligibility check, no re-resolution.
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if reader.listQuery.Database != "db_a" {
			t.Fatalf("list query database = %q, want db_a", reader.listQuery.Database)
		}
	})
}

func TestQuerySavedStatementServiceCreate(t *testing.T) {
	t.Run("creates personal statement for any actor", func(t *testing.T) {
		// Given: a non-admin actor with a valid target.
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{},
			&fakeSavedStatementWriter{
				createResp: model.QuerySavedStatement{ID: 1},
			},
			fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 22}}},
			&fakeSavedStatementGuard{},
		)

		// When: editor creates a personal statement.
		actor := AuthenticatedUser{ID: 1, Role: "editor"}
		req := model.QuerySavedStatementCreateRequest{
			Name:      "Test",
			Statement: "SELECT 1",
			Scope:     model.QuerySavedStatementPersonal,
		}
		_, err := svc.Create(context.Background(), actor, 22, req)

		// Then: creation succeeds.
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("rejects shared template for non-admin", func(t *testing.T) {
		// Given: a non-admin actor.
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{},
			&fakeSavedStatementWriter{},
			fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 22}}},
			&fakeSavedStatementGuard{},
		)

		// When: editor tries to create a shared template.
		actor := AuthenticatedUser{ID: 1, Role: "editor"}
		req := model.QuerySavedStatementCreateRequest{
			Name:      "Test",
			Statement: "SELECT 1",
			Scope:     model.QuerySavedStatementSharedTemplate,
		}
		_, err := svc.Create(context.Background(), actor, 22, req)

		// Then: ErrQueryForbidden is returned.
		if !errors.Is(err, ErrQueryForbidden) {
			t.Errorf("expected ErrQueryForbidden, got %v", err)
		}
	})

	t.Run("rejects invalid SQL", func(t *testing.T) {
		// Given: a guard that rejects the statement.
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{},
			&fakeSavedStatementWriter{},
			fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 22}}},
			&fakeSavedStatementGuard{err: ErrQueryStatementNotAllowed},
		)

		// When: actor tries to save a disallowed statement.
		actor := AuthenticatedUser{ID: 1, Role: "editor"}
		req := model.QuerySavedStatementCreateRequest{
			Name:      "Test",
			Statement: "DROP TABLE orders",
			Scope:     model.QuerySavedStatementPersonal,
		}
		_, err := svc.Create(context.Background(), actor, 22, req)

		// Then: ErrQueryValidationFailed wraps the guard error.
		if !errors.Is(err, ErrQueryValidationFailed) {
			t.Errorf("expected ErrQueryValidationFailed, got %v", err)
		}
	})

	t.Run("rejects missing target", func(t *testing.T) {
		// Given: a target that does not exist.
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{},
			&fakeSavedStatementWriter{},
			fakeTargetRepo{targets: nil},
			&fakeSavedStatementGuard{},
		)

		// When: creating a statement for a nonexistent target.
		actor := AuthenticatedUser{ID: 1, Role: "editor"}
		req := model.QuerySavedStatementCreateRequest{
			Name:      "Test",
			Statement: "SELECT 1",
			Scope:     model.QuerySavedStatementPersonal,
		}
		_, err := svc.Create(context.Background(), actor, 999, req)

		// Then: ErrQueryTargetNotFound is returned.
		if !errors.Is(err, ErrQueryTargetNotFound) {
			t.Errorf("expected ErrQueryTargetNotFound, got %v", err)
		}
	})

	t.Run("creates shared template for admin", func(t *testing.T) {
		// Given: an admin actor with a valid target.
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{},
			&fakeSavedStatementWriter{
				createResp: model.QuerySavedStatement{ID: 2, Scope: model.QuerySavedStatementSharedTemplate},
			},
			fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 22}}},
			&fakeSavedStatementGuard{},
		)

		// When: admin creates a shared template.
		actor := AuthenticatedUser{ID: 1, Role: "admin"}
		req := model.QuerySavedStatementCreateRequest{
			Name:      "Shared",
			Statement: "SELECT 1",
			Scope:     model.QuerySavedStatementSharedTemplate,
		}
		_, err := svc.Create(context.Background(), actor, 22, req)

		// Then: creation succeeds.
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("persists declarations without accepting values", func(t *testing.T) {
		writer := &fakeSavedStatementWriter{createResp: model.QuerySavedStatement{ID: 1}}
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{},
			writer,
			fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 22}}},
			&fakeSavedStatementGuard{},
		)

		err := error(nil)
		_, err = svc.Create(context.Background(), AuthenticatedUser{ID: 1, Role: "editor"}, 22, model.QuerySavedStatementCreateRequest{
			Name:      "Status query",
			Statement: "SELECT 1 WHERE status = :status",
			Scope:     model.QuerySavedStatementPersonal,
			Parameters: []model.QuerySavedStatementParameterDefinition{
				{Name: "status", Type: model.QuerySavedStatementParameterString},
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(writer.createReq.Parameters) != 1 || writer.createReq.Parameters[0].Name != "status" {
			t.Fatalf("writer parameters = %#v, want status declaration", writer.createReq.Parameters)
		}
	})

	t.Run("rejects undeclared placeholders before repository mutation", func(t *testing.T) {
		writer := &fakeSavedStatementWriter{}
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{},
			writer,
			fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 22}}},
			&fakeSavedStatementGuard{},
		)

		_, err := svc.Create(context.Background(), AuthenticatedUser{ID: 1, Role: "editor"}, 22, model.QuerySavedStatementCreateRequest{
			Name:      "Invalid",
			Statement: "SELECT 1 WHERE status = :status",
			Scope:     model.QuerySavedStatementPersonal,
			Parameters: []model.QuerySavedStatementParameterDefinition{
				{Name: "other", Type: model.QuerySavedStatementParameterString},
			},
		})
		if !errors.Is(err, ErrQueryValidationFailed) {
			t.Fatalf("expected validation error, got %v", err)
		}
		if writer.createReq.Name != "" {
			t.Fatal("repository mutation occurred after invalid placeholder declaration")
		}
	})
}

func TestQuerySavedStatementServiceUpdate(t *testing.T) {
	t.Run("returns not found for missing statement", func(t *testing.T) {
		// Given: a writer that returns sql.ErrNoRows on update.
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{},
			&fakeSavedStatementWriter{updateErr: sql.ErrNoRows},
			fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 22}}},
			&fakeSavedStatementGuard{},
		)

		// When: updating a nonexistent statement.
		actor := AuthenticatedUser{ID: 1, Role: "editor"}
		req := model.QuerySavedStatementUpdateRequest{
			Name:      "Updated",
			Statement: "SELECT 2",
		}
		err := svc.Update(context.Background(), actor, 22, 999, req)

		// Then: ErrQuerySavedStatementNotFound is returned.
		if !errors.Is(err, ErrQuerySavedStatementNotFound) {
			t.Errorf("expected ErrQuerySavedStatementNotFound, got %v", err)
		}
	})

	t.Run("rejects invalid SQL on update", func(t *testing.T) {
		// Given: a guard that rejects the statement.
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{},
			&fakeSavedStatementWriter{},
			fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 22}}},
			&fakeSavedStatementGuard{err: ErrQueryStatementNotAllowed},
		)

		// When: updating with a disallowed statement.
		actor := AuthenticatedUser{ID: 1, Role: "editor"}
		req := model.QuerySavedStatementUpdateRequest{
			Name:      "Bad",
			Statement: "DROP TABLE t",
		}
		err := svc.Update(context.Background(), actor, 22, 1, req)

		// Then: ErrQueryValidationFailed wraps the guard error.
		if !errors.Is(err, ErrQueryValidationFailed) {
			t.Errorf("expected ErrQueryValidationFailed, got %v", err)
		}
	})

	t.Run("rejects non-admin updating shared template", func(t *testing.T) {
		// Given: a shared_template statement owned by user 2.
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{
				getResp: model.QuerySavedStatement{
					ID:          1,
					OwnerUserID: 2,
					Scope:       model.QuerySavedStatementSharedTemplate,
				},
			},
			&fakeSavedStatementWriter{},
			fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 22}}},
			&fakeSavedStatementGuard{},
		)

		// When: a non-admin actor tries to update a shared template.
		actor := AuthenticatedUser{ID: 1, Role: "editor"}
		req := model.QuerySavedStatementUpdateRequest{
			Name:      "Updated",
			Statement: "SELECT 2",
		}
		err := svc.Update(context.Background(), actor, 22, 1, req)

		// Then: ErrQueryForbidden is returned.
		if !errors.Is(err, ErrQueryForbidden) {
			t.Errorf("expected ErrQueryForbidden, got %v", err)
		}
	})

	t.Run("rejects non-owner updating another user's personal statement", func(t *testing.T) {
		// Given: a personal statement owned by user 2.
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{
				getResp: model.QuerySavedStatement{
					ID:          1,
					OwnerUserID: 2,
					Scope:       model.QuerySavedStatementPersonal,
				},
			},
			&fakeSavedStatementWriter{},
			fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 22}}},
			&fakeSavedStatementGuard{},
		)

		// When: a non-owner actor (id=1) tries to update user 2's personal statement.
		actor := AuthenticatedUser{ID: 1, Role: "editor"}
		req := model.QuerySavedStatementUpdateRequest{
			Name:      "Updated",
			Statement: "SELECT 2",
		}
		err := svc.Update(context.Background(), actor, 22, 1, req)

		// Then: ErrQuerySavedStatementNotFound is returned (owner mismatch).
		if !errors.Is(err, ErrQuerySavedStatementNotFound) {
			t.Errorf("expected ErrQuerySavedStatementNotFound, got %v", err)
		}
	})

	t.Run("admin cannot update another user's personal statement by role alone", func(t *testing.T) {
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{
				getResp: model.QuerySavedStatement{
					ID:          1,
					OwnerUserID: 2,
					Scope:       model.QuerySavedStatementPersonal,
				},
			},
			&fakeSavedStatementWriter{},
			fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 22}}},
			&fakeSavedStatementGuard{},
		)

		err := svc.Update(context.Background(), AuthenticatedUser{ID: 1, Role: "admin"}, 22, 1, model.QuerySavedStatementUpdateRequest{
			Name:      "Updated",
			Statement: "SELECT 2",
		})
		if !errors.Is(err, ErrQuerySavedStatementNotFound) {
			t.Fatalf("expected personal template to remain hidden from admin, got %v", err)
		}
	})

	t.Run("rejects missing target on update", func(t *testing.T) {
		// Given: a target that does not exist.
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{},
			&fakeSavedStatementWriter{},
			fakeTargetRepo{targets: nil},
			&fakeSavedStatementGuard{},
		)

		// When: updating a statement for a nonexistent target.
		actor := AuthenticatedUser{ID: 1, Role: "editor"}
		req := model.QuerySavedStatementUpdateRequest{
			Name:      "Updated",
			Statement: "SELECT 2",
		}
		err := svc.Update(context.Background(), actor, 999, 1, req)

		// Then: ErrQueryTargetNotFound is returned.
		if !errors.Is(err, ErrQueryTargetNotFound) {
			t.Errorf("expected ErrQueryTargetNotFound, got %v", err)
		}
	})

	t.Run("admin successfully updates shared template", func(t *testing.T) {
		// Given: a shared_template statement owned by user 2.
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{
				getResp: model.QuerySavedStatement{
					ID:          1,
					OwnerUserID: 2,
					Scope:       model.QuerySavedStatementSharedTemplate,
				},
			},
			&fakeSavedStatementWriter{},
			fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 22}}},
			&fakeSavedStatementGuard{},
		)

		// When: an admin actor updates a shared template.
		actor := AuthenticatedUser{ID: 1, Role: "admin"}
		req := model.QuerySavedStatementUpdateRequest{
			Name:      "Updated by admin",
			Statement: "SELECT 2",
		}
		err := svc.Update(context.Background(), actor, 22, 1, req)

		// Then: update succeeds without error.
		if err != nil {
			t.Fatalf("expected nil error for admin updating shared template, got %v", err)
		}
	})

	t.Run("owner successfully updates own personal statement", func(t *testing.T) {
		// Given: a personal statement owned by user 1.
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{
				getResp: model.QuerySavedStatement{
					ID:          1,
					OwnerUserID: 1,
					Scope:       model.QuerySavedStatementPersonal,
				},
			},
			&fakeSavedStatementWriter{},
			fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 22}}},
			&fakeSavedStatementGuard{},
		)

		// When: the owner updates their own personal statement.
		actor := AuthenticatedUser{ID: 1, Role: "editor"}
		req := model.QuerySavedStatementUpdateRequest{
			Name:      "My updated query",
			Statement: "SELECT 2",
		}
		err := svc.Update(context.Background(), actor, 22, 1, req)

		// Then: update succeeds without error.
		if err != nil {
			t.Fatalf("expected nil error for owner updating own personal, got %v", err)
		}
	})

	t.Run("rejects demoted viewer updating own personal statement", func(t *testing.T) {
		writer := &fakeSavedStatementWriter{}
		readerCalled := false
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{
				getResp: model.QuerySavedStatement{
					ID:          1,
					OwnerUserID: 43,
					Scope:       model.QuerySavedStatementPersonal,
				},
				getHook: func() { readerCalled = true },
			},
			writer,
			fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 22}}},
			&fakeSavedStatementGuard{},
		)

		err := svc.Update(context.Background(), AuthenticatedUser{ID: 43, Role: "viewer"}, 22, 1, model.QuerySavedStatementUpdateRequest{
			Name:      "Viewer edit",
			Statement: "SELECT 2",
		})
		if !errors.Is(err, ErrQueryForbidden) {
			t.Fatalf("expected ErrQueryForbidden for viewer update, got %v", err)
		}
		if readerCalled || writer.updateCalled {
			t.Fatalf("viewer update must fail before reader/writer: readerCalled=%v updateCalled=%v", readerCalled, writer.updateCalled)
		}
	})
}

func TestQuerySavedStatementServiceDelete(t *testing.T) {
	t.Run("returns not found for missing statement", func(t *testing.T) {
		// Given: a writer that returns sql.ErrNoRows on delete.
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{},
			&fakeSavedStatementWriter{deleteErr: sql.ErrNoRows},
			fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 22}}},
			&fakeSavedStatementGuard{},
		)

		// When: deleting a nonexistent statement.
		actor := AuthenticatedUser{ID: 1, Role: "editor"}
		err := svc.Delete(context.Background(), actor, 22, 999)

		// Then: ErrQuerySavedStatementNotFound is returned.
		if !errors.Is(err, ErrQuerySavedStatementNotFound) {
			t.Errorf("expected ErrQuerySavedStatementNotFound, got %v", err)
		}
	})

	t.Run("returns error for missing target", func(t *testing.T) {
		// Given: a target that does not exist.
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{},
			&fakeSavedStatementWriter{},
			fakeTargetRepo{targets: nil},
			&fakeSavedStatementGuard{},
		)

		// When: deleting from a nonexistent target.
		actor := AuthenticatedUser{ID: 1, Role: "editor"}
		err := svc.Delete(context.Background(), actor, 999, 1)

		// Then: ErrQueryTargetNotFound is returned.
		if !errors.Is(err, ErrQueryTargetNotFound) {
			t.Errorf("expected ErrQueryTargetNotFound, got %v", err)
		}
	})

	t.Run("rejects non-admin deleting shared template", func(t *testing.T) {
		// Given: a shared_template statement owned by user 2.
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{
				getResp: model.QuerySavedStatement{
					ID:          1,
					OwnerUserID: 2,
					Scope:       model.QuerySavedStatementSharedTemplate,
				},
			},
			&fakeSavedStatementWriter{},
			fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 22}}},
			&fakeSavedStatementGuard{},
		)

		// When: a non-admin actor tries to delete a shared template.
		actor := AuthenticatedUser{ID: 1, Role: "editor"}
		err := svc.Delete(context.Background(), actor, 22, 1)

		// Then: ErrQueryForbidden is returned.
		if !errors.Is(err, ErrQueryForbidden) {
			t.Errorf("expected ErrQueryForbidden, got %v", err)
		}
	})

	t.Run("rejects non-owner deleting another user's personal statement", func(t *testing.T) {
		// Given: a personal statement owned by user 2.
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{
				getResp: model.QuerySavedStatement{
					ID:          1,
					OwnerUserID: 2,
					Scope:       model.QuerySavedStatementPersonal,
				},
			},
			&fakeSavedStatementWriter{},
			fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 22}}},
			&fakeSavedStatementGuard{},
		)

		// When: a non-owner actor (id=1) tries to delete user 2's personal statement.
		actor := AuthenticatedUser{ID: 1, Role: "editor"}
		err := svc.Delete(context.Background(), actor, 22, 1)

		// Then: ErrQuerySavedStatementNotFound is returned (owner mismatch).
		if !errors.Is(err, ErrQuerySavedStatementNotFound) {
			t.Errorf("expected ErrQuerySavedStatementNotFound, got %v", err)
		}
	})

	t.Run("admin successfully deletes shared template", func(t *testing.T) {
		// Given: a shared_template statement.
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{
				getResp: model.QuerySavedStatement{
					ID:          1,
					OwnerUserID: 2,
					Scope:       model.QuerySavedStatementSharedTemplate,
				},
			},
			&fakeSavedStatementWriter{},
			fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 22}}},
			&fakeSavedStatementGuard{},
		)

		// When: an admin deletes a shared template.
		actor := AuthenticatedUser{ID: 1, Role: "admin"}
		err := svc.Delete(context.Background(), actor, 22, 1)

		// Then: delete succeeds.
		if err != nil {
			t.Fatalf("expected nil error for admin deleting shared template, got %v", err)
		}
	})

	t.Run("owner successfully deletes own personal statement", func(t *testing.T) {
		// Given: a personal statement owned by user 1.
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{
				getResp: model.QuerySavedStatement{
					ID:          1,
					OwnerUserID: 1,
					Scope:       model.QuerySavedStatementPersonal,
				},
			},
			&fakeSavedStatementWriter{},
			fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 22}}},
			&fakeSavedStatementGuard{},
		)

		// When: the owner deletes their own personal statement.
		actor := AuthenticatedUser{ID: 1, Role: "editor"}
		err := svc.Delete(context.Background(), actor, 22, 1)

		// Then: delete succeeds.
		if err != nil {
			t.Fatalf("expected nil error for owner deleting own personal, got %v", err)
		}
	})

	t.Run("rejects demoted viewer deleting own personal statement", func(t *testing.T) {
		writer := &fakeSavedStatementWriter{}
		readerCalled := false
		svc := NewQuerySavedStatementService(
			&fakeSavedStatementReader{
				getResp: model.QuerySavedStatement{
					ID:          1,
					OwnerUserID: 43,
					Scope:       model.QuerySavedStatementPersonal,
				},
				getHook: func() { readerCalled = true },
			},
			writer,
			fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 22}}},
			&fakeSavedStatementGuard{},
		)

		err := svc.Delete(context.Background(), AuthenticatedUser{ID: 43, Role: "viewer"}, 22, 1)
		if !errors.Is(err, ErrQueryForbidden) {
			t.Fatalf("expected ErrQueryForbidden for viewer delete, got %v", err)
		}
		if readerCalled || writer.deleteCalled {
			t.Fatalf("viewer delete must fail before reader/writer: readerCalled=%v deleteCalled=%v", readerCalled, writer.deleteCalled)
		}
	})
}
