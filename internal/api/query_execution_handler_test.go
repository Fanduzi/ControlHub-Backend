// Package api provides tests for the query execution handlers.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

var qeTestNow = time.Date(2026, 6, 22, 8, 0, 0, 0, time.UTC)

// stubQueryExec is a configurable queryExecutionAPI stub for handler tests.
type stubQueryExec struct {
	executeResp    model.QueryExecuteResponse
	executeErr     error
	listItems      []model.QueryExecutionListItem
	listErr        error
	navResp        model.RelatedRecordNavigationResponse
	navErr         error
	gotIdentity    model.QueryExecutionIdentity
	gotRole        string
	gotTargetID    uint64
	gotMaxRows     int
	gotPagination  *model.QueryExecutePaginationRequest
	gotClientKey   string
	gotStatement   string
	gotDatabase    string
	gotSchema      string
	gotNavRequest  model.RelatedRecordNavigationRequest
	gotQuery       model.QueryExecutionListQuery
	executeCalled  bool
	listCalled     bool
	navCalled      bool
	templateResp   model.QueryExecuteResponse
	templateErr    error
	templateReq    model.QuerySavedStatementExecuteRequest
	templateStmt   uint64
	templateCalled bool
	activeItems    []model.ActiveQueryItem
	activeListErr  error
	killResp       model.KillActiveQueryResult
	killErr        error
	gotKillID      string
	gotKillReason  string
	gotActiveActor service.AuthenticatedUser
}

type stubQueryExecutionStatement struct {
	response    model.QueryExecutionStatementResponse
	err         error
	actorUserID uint64
	targetID    uint64
	executionID uint64
}

func (s *stubQueryExecutionStatement) GetExecutionStatement(_ context.Context, actorUserID, targetID, executionID uint64) (model.QueryExecutionStatementResponse, error) {
	s.actorUserID = actorUserID
	s.targetID = targetID
	s.executionID = executionID
	return s.response, s.err
}

func (s *stubQueryExec) Execute(_ context.Context, identity model.QueryExecutionIdentity, targetID uint64, req model.QueryExecuteRequest) (model.QueryExecuteResponse, error) {
	s.executeCalled = true
	s.gotIdentity = identity
	s.gotTargetID = targetID
	s.gotMaxRows = req.MaxRows
	s.gotPagination = req.Pagination
	s.gotClientKey = req.ClientExecutionID
	s.gotStatement = req.Statement
	s.gotDatabase = req.Database
	s.gotSchema = req.Schema
	resp := s.executeResp
	if req.Pagination != nil {
		resp.Pagination = &model.QueryExecutePaginationResponse{
			Page:            req.Pagination.Page,
			PageSize:        req.Pagination.PageSize,
			HasPreviousPage: req.Pagination.Page > 1,
			HasNextPage:     false,
		}
	}
	return resp, s.executeErr
}

func (s *stubQueryExec) ExecuteSavedStatement(_ context.Context, actorUserID, targetID, statementID uint64, req model.QuerySavedStatementExecuteRequest) (model.QueryExecuteResponse, error) {
	s.templateCalled = true
	s.gotIdentity = model.QueryExecutionIdentity{Kind: model.QueryExecutionActorUser, ID: actorUserID}
	s.gotTargetID = targetID
	s.templateStmt = statementID
	s.templateReq = req
	return s.templateResp, s.templateErr
}

func (s *stubQueryExec) ListOwnAIExecutions(context.Context, model.QueryExecutionIdentity, uint64, uint64) (model.PersonalExecutionPage, error) {
	return model.PersonalExecutionPage{Items: []model.PersonalExecutionSummary{}}, nil
}

func (s *stubQueryExec) ListHistory(_ context.Context, identity model.QueryExecutionIdentity, actorRole string, targetID uint64, q model.QueryExecutionListQuery) (*model.QueryExecutionCursorPage, error) {
	s.listCalled = true
	s.gotIdentity = identity
	s.gotTargetID = targetID
	s.gotRole = actorRole
	s.gotQuery = q
	if s.listErr != nil {
		return nil, s.listErr
	}
	page := &model.QueryExecutionCursorPage{Items: s.listItems}
	if q.Page > 0 {
		p, ps := model.NormalizePagination(q.Page, q.PageSize)
		info := model.NewPageInfo(p, ps, len(s.listItems))
		page.PageInfo = &info
	}
	return page, nil
}

// QueryEvidencePersistenceFailures returns the stub counter (0); the live
// counter path is covered by repository/integration tests.
func (s *stubQueryExec) QueryEvidencePersistenceFailures() int64 { return 0 }

func (s *stubQueryExec) ListActiveQueries(_ context.Context, caller service.AuthenticatedUser) ([]model.ActiveQueryItem, error) {
	s.gotActiveActor = caller
	if s.activeListErr != nil {
		return nil, s.activeListErr
	}
	if s.activeItems == nil {
		return []model.ActiveQueryItem{}, nil
	}
	return s.activeItems, nil
}

func (s *stubQueryExec) KillActiveQuery(_ context.Context, caller service.AuthenticatedUser, activeID string, reason string) (model.KillActiveQueryResult, error) {
	s.gotActiveActor = caller
	s.gotKillID = activeID
	s.gotKillReason = reason
	if s.killErr != nil {
		return model.KillActiveQueryResult{}, s.killErr
	}
	resp := s.killResp
	if resp.ActiveID == "" {
		resp.ActiveID = activeID
	}
	if resp.Status == "" {
		resp.Status = model.ActiveQueryKillStatusCancelRequested
	}
	if resp.KilledByUserID == 0 {
		resp.KilledByUserID = caller.ID
	}
	if resp.KilledAt.IsZero() {
		resp.KilledAt = qeTestNow
	}
	return resp, nil
}

// execItems projects persisted terminal rows into the mixed-history item
// shape the handler serializes — the service performs this projection for
// real; the stub mirrors it so handler tests see the v2 wire shape.
func execItems(recs ...model.QueryExecutionRecord) []model.QueryExecutionListItem {
	items := make([]model.QueryExecutionListItem, 0, len(recs))
	for _, rec := range recs {
		id := rec.ID
		created := rec.CreatedAt
		items = append(items, model.QueryExecutionListItem{
			Kind:                    model.QueryExecutionListItemExecution,
			ID:                      &id,
			TargetResourceID:        rec.TargetResourceID,
			ClientExecutionID:       rec.ClientExecutionID,
			ActorUserID:             rec.ActorUserID,
			ActorMachinePrincipalID: rec.ActorMachinePrincipalID,
			Actor:                   rec.Actor,
			Engine:                  rec.Engine,
			DatabaseName:            rec.DatabaseName,
			SchemaName:              rec.SchemaName,
			StatementDigest:         rec.StatementDigest,
			StatementPreview:        rec.StatementPreview,
			CanRestore:              rec.CanRestore,
			Status:                  model.QueryExecutionViewStatus(rec.Status),
			RemoteState:             rec.RemoteState,
			RowCount:                rec.RowCount,
			DurationMs:              rec.DurationMs,
			ErrorCode:               rec.ErrorCode,
			ErrorMessage:            rec.ErrorMessage,
			CreatedAt:               &created,
		})
	}
	return items
}

func (s *stubQueryExec) NavigateRelatedRecords(_ context.Context, actorUserID uint64, targetID uint64, req model.RelatedRecordNavigationRequest) (model.RelatedRecordNavigationResponse, error) {
	s.navCalled = true
	s.gotIdentity = model.QueryExecutionIdentity{Kind: model.QueryExecutionActorUser, ID: actorUserID}
	s.gotTargetID = targetID
	s.gotNavRequest = req
	return s.navResp, s.navErr
}

func newQueryExecRouter(stub queryExecutionAPI) *chi.Mux {
	deps := Dependencies{
		AuthService:           service.NewAuthService(testAuthUsers, "qe-test-secret"),
		QueryExecutionService: stub,
		QueryExecutionAuth: QueryExecutionAuthConfig{
			Clock: fixedClock(qeTestNow),
		},
	}
	return NewRouter(deps)
}

func newQueryExecutionStatementRouter(stub queryExecutionStatementAPI) *chi.Mux {
	return NewRouter(Dependencies{
		AuthService:                    service.NewAuthService(testAuthUsers, "qe-test-secret"),
		QueryExecutionStatementService: stub,
		QueryExecutionAuth:             QueryExecutionAuthConfig{Clock: fixedClock(qeTestNow)},
	})
}

func TestQueryExecutionStatementReturnsOnlyAuthenticatedOwnerStatement(t *testing.T) {
	stub := &stubQueryExecutionStatement{response: model.QueryExecutionStatementResponse{Statement: "select private_value"}}
	recorder := httptest.NewRecorder()
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	newQueryExecutionStatementRouter(stub).ServeHTTP(recorder, qeRequest(http.MethodGet, "/query-targets/22/executions/91/statement", "", token))

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
	}
	if stub.actorUserID != 42 || stub.targetID != 22 || stub.executionID != 91 {
		t.Fatalf("owner/target/execution = %d/%d/%d", stub.actorUserID, stub.targetID, stub.executionID)
	}
	if got := strings.TrimSpace(recorder.Body.String()); got != `{"statement":"select private_value"}` {
		t.Fatalf("body = %s", got)
	}
}

func TestQueryExecutionStatementMapsAllMismatchesToNotFound(t *testing.T) {
	stub := &stubQueryExecutionStatement{err: service.ErrQueryExecutionNotFound}
	recorder := httptest.NewRecorder()
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	newQueryExecutionStatementRouter(stub).ServeHTTP(recorder, qeRequest(http.MethodGet, "/query-targets/22/executions/91/statement", "", token))

	if recorder.Code != http.StatusNotFound || !strings.Contains(recorder.Body.String(), `"error":"query_execution_not_found"`) {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
}

func TestQueryExecutionStatementRejectsInvalidIDsBeforeService(t *testing.T) {
	stub := &stubQueryExecutionStatement{}
	recorder := httptest.NewRecorder()
	token := mintToken(t, "qe-test-secret", 42, "viewer", qeTestNow)

	newQueryExecutionStatementRouter(stub).ServeHTTP(recorder, qeRequest(http.MethodGet, "/query-targets/22/executions/not-an-id/statement", "", token))

	if recorder.Code != http.StatusBadRequest || stub.actorUserID != 0 {
		t.Fatalf("status/service = %d/%d; body=%s", recorder.Code, stub.actorUserID, recorder.Body.String())
	}
}

func TestQueryExecutionStatementRequiresFreshUser(t *testing.T) {
	stub := &stubQueryExecutionStatement{}
	recorder := httptest.NewRecorder()
	stale := mintToken(t, "qe-test-secret", 42, "viewer", qeTestNow.Add(-MaxQueryTokenAge-time.Minute))

	newQueryExecutionStatementRouter(stub).ServeHTTP(recorder, qeRequest(http.MethodGet, "/query-targets/22/executions/91/statement", "", stale))

	if recorder.Code != http.StatusUnauthorized || stub.actorUserID != 0 {
		t.Fatalf("status/service = %d/%d; body=%s", recorder.Code, stub.actorUserID, recorder.Body.String())
	}
}

func qeRequest(method, path, body, bearer string) *http.Request {
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.Header.Set("Content-Type", "application/json")
	return req
}

func TestQueryExecution_Execute_Success(t *testing.T) {
	stub := &stubQueryExec{executeResp: model.QueryExecuteResponse{
		Status:   model.QueryExecutionSuccess,
		RowCount: 1,
		Columns:  []model.QueryResultColumn{{Name: "value", DatabaseType: "BIGINT"}},
		Rows:     [][]any{{int64(1)}},
	}}
	router := newQueryExecRouter(stub)
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	// WHY: the actor must come from the verified token, never from the request
	// body. The body carries only the statement and maxRows.
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute", `{"statement":"select 1","maxRows":50}`, token))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if !stub.executeCalled {
		t.Fatal("Execute was not called")
	}
	if stub.gotIdentity != (model.QueryExecutionIdentity{Kind: model.QueryExecutionActorUser, ID: 42}) {
		t.Fatalf("identity passed to service = %+v, want verified User 42", stub.gotIdentity)
	}
	if stub.gotTargetID != 22 {
		t.Fatalf("target id = %d, want 22", stub.gotTargetID)
	}
	if stub.gotMaxRows != 50 {
		t.Fatalf("maxRows = %d, want 50", stub.gotMaxRows)
	}
	if !strings.Contains(rec.Body.String(), `"status":"success"`) {
		t.Fatalf("response missing success status: %s", rec.Body.String())
	}
}

func TestQueryExecution_Execute_InvalidID(t *testing.T) {
	router := newQueryExecRouter(&stubQueryExec{})
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/abc/execute", `{"statement":"select 1"}`, token))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "validation_failed") {
		t.Fatalf("body = %s, want validation_failed", rec.Body.String())
	}
}

func TestQueryExecution_Execute_UnsafeStatement(t *testing.T) {
	router := newQueryExecRouter(&stubQueryExec{
		executeErr: fmt.Errorf("%w: only a single SELECT statement is allowed", service.ErrQueryValidationFailed),
	})
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute", `{"statement":"delete from t"}`, token))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "validation_failed") {
		t.Fatalf("body = %s, want validation_failed", rec.Body.String())
	}
}

func TestQueryExecution_Execute_DisabledTarget(t *testing.T) {
	router := newQueryExecRouter(&stubQueryExec{executeErr: service.ErrQueryNotAllowed})
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute", `{"statement":"select 1"}`, token))

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "query_not_allowed") {
		t.Fatalf("body = %s, want query_not_allowed", rec.Body.String())
	}
}

// TestQueryExecution_Execute_DisclosureBlocked proves execute-path disclosure
// refusals publish query_result_disclosure_blocked, not query_not_allowed.
// WHY: wrapping both sentinels used to collapse to query_not_allowed because
// writeQueryExecutionError matched ErrQueryNotAllowed first; operators then
// could not tell a policy block from a target that is not enabled.
func TestQueryExecution_Execute_DisclosureBlocked(t *testing.T) {
	router := newQueryExecRouter(&stubQueryExec{
		executeErr: fmt.Errorf("%w: %w", service.ErrQueryNotAllowed, service.ErrQueryDisclosureBlocked),
	})
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute", `{"statement":"select 1"}`, token))

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body.Error != "query_result_disclosure_blocked" {
		t.Fatalf("error = %q, want query_result_disclosure_blocked", body.Error)
	}
}

// TestQueryExecution_Execute_ApplyDisclosureBlocked proves an Apply-path
// disclosure block (after the executor returns rows) publishes
// query_result_disclosure_blocked through the real service and handler.
// WHY: classifyExecutorError used to return ErrQueryNotAllowed for Apply
// failures, so the HTTP envelope lied even after Preflight wrapping was fixed.
func TestQueryExecution_Execute_ApplyDisclosureBlocked(t *testing.T) {
	svc := newApplyPathBlockedService()
	router := newQueryExecRouter(svc)
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute", `{"statement":"select 1"}`, token))

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body.Error != "query_result_disclosure_blocked" {
		t.Fatalf("error = %q, want query_result_disclosure_blocked", body.Error)
	}
}

// TestQueryExecution_Execute_BackendFailure proves an internal producer fault
// on the shared chain (e.g. corrupt result evidence rejected before Apply,
// T8-B-R1) publishes the controlled 502/query_backend_error envelope — never
// the disclosure-refusal 403 or the contract 409.
func TestQueryExecution_Execute_BackendFailure(t *testing.T) {
	router := newQueryExecRouter(&stubQueryExec{executeErr: service.ErrQueryBackendFailure})
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute", `{"statement":"select 1"}`, token))

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body.Error != "query_backend_error" {
		t.Fatalf("error = %q, want query_backend_error", body.Error)
	}
	if json.Valid(rec.Body.Bytes()) && bytes.Contains(rec.Body.Bytes(), []byte(`"rows"`)) {
		t.Fatalf("backend failure leaked a rows payload: %s", rec.Body.String())
	}
}

func TestQueryExecution_Execute_RejectsActorIDInBody(t *testing.T) {
	stub := &stubQueryExec{}
	router := newQueryExecRouter(stub)
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	// WHY: the handler must never accept an actor id from the request body.
	// Strict decoding rejects the unknown actorUserId field outright.
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute", `{"statement":"select 1","actorUserId":999}`, token))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (actor id must not be accepted in body)", rec.Code)
	}
	if stub.executeCalled {
		t.Fatal("Execute must not run when the body carries an actor id")
	}
}

func TestQueryExecution_Execute_MissingBearer(t *testing.T) {
	router := newQueryExecRouter(&stubQueryExec{})

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute", `{"statement":"select 1"}`, ""))

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

func TestQueryExecution_Execute_InvalidBearer(t *testing.T) {
	router := newQueryExecRouter(&stubQueryExec{})

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute", `{"statement":"select 1"}`, "not-a-valid-token"))

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

func TestQueryExecution_ListHistory(t *testing.T) {
	items := []model.QueryExecutionRecord{
		{
			ID: 1, TargetResourceID: 22, ActorUserID: 42,
			Actor:  model.QueryExecutionActor{DisplayName: "ControlHub Admin"},
			Status: model.QueryExecutionSuccess, RowCount: 1, CreatedAt: qeTestNow, CanRestore: true,
		},
		{
			ID: 2, TargetResourceID: 22, ActorUserID: 42,
			Actor:  model.QueryExecutionActor{DisplayName: "ControlHub Admin"},
			Status: model.QueryExecutionRejected, CreatedAt: qeTestNow,
		},
	}
	stub := &stubQueryExec{listItems: execItems(items...)}
	router := newQueryExecRouter(stub)
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodGet, "/query-targets/22/executions?page=1&pageSize=20", "", token))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if stub.gotIdentity.ID != 42 {
		t.Fatalf("actor passed to ListHistory = %d, want 42 from token", stub.gotIdentity.ID)
	}
	if stub.gotRole != "admin" {
		t.Fatalf("role passed to ListHistory = %q, want admin", stub.gotRole)
	}
	body := rec.Body.String()
	// WHY: explicit ?page= triggers offset mode → response carries pageInfo and nextCursor:null.
	if !strings.Contains(body, `"items"`) || !strings.Contains(body, `"pageInfo"`) {
		t.Fatalf("response missing items/pageInfo: %s", body)
	}
	if !strings.Contains(body, `"nextCursor":null`) {
		t.Fatalf("offset mode response must include nextCursor:null: %s", body)
	}
	// WHY: history must carry metadata only, never full result rows.
	if strings.Contains(body, `"rows"`) {
		t.Fatalf("history response must not include result rows: %s", body)
	}
	// WHY: public history uses nested actor.displayName, never actorUserId.
	if strings.Contains(body, `"actorUserId"`) {
		t.Fatalf("history must not expose actorUserId: %s", body)
	}
	if !strings.Contains(body, `"displayName":"ControlHub Admin"`) {
		t.Fatalf("history missing actor.displayName: %s", body)
	}
	if !strings.Contains(body, `"canRestore":true`) || !strings.Contains(body, `"canRestore":false`) {
		t.Fatalf("history must publish server-computed restore eligibility for every row: %s", body)
	}
}

func TestQueryExecution_ListHistory_OptInLosslessID(t *testing.T) {
	items := execItems(model.QueryExecutionRecord{ID: ^uint64(0), TargetResourceID: 22, Status: model.QueryExecutionSuccess, CreatedAt: qeTestNow})
	router := newQueryExecRouter(&stubQueryExec{listItems: items})
	token := mintToken(t, "qe-test-secret", 42, "editor", qeTestNow)
	for _, tc := range []struct{ header, wire string }{
		{"lossless", `"id":"18446744073709551615"`},
		{"", `"id":18446744073709551615`},
	} {
		req := qeRequest(http.MethodGet, "/query-targets/22/executions", "", token)
		req.Header.Set("X-ControlHub-Execution-Id-Format", tc.header)
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), tc.wire) {
			t.Fatalf("format %q returned %d %s", tc.header, res.Code, res.Body.String())
		}
	}
}

func TestQueryExecution_ListHistory_UnknownTarget(t *testing.T) {
	router := newQueryExecRouter(&stubQueryExec{listErr: service.ErrQueryTargetNotFound})
	token := mintToken(t, "qe-test-secret", 42, "editor", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodGet, "/query-targets/999/executions", "", token))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "query_target_not_found") {
		t.Fatalf("body = %s, want query_target_not_found", rec.Body.String())
	}
}

func TestQueryExecution_ListHistory_PassesNonAdminRole(t *testing.T) {
	stub := &stubQueryExec{listItems: nil}
	router := newQueryExecRouter(stub)
	token := mintToken(t, "qe-test-secret", 7, "editor", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodGet, "/query-targets/22/executions", "", token))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if stub.gotIdentity.ID != 7 || stub.gotRole != "editor" {
		t.Fatalf("got actor=%d role=%q, want 7/editor", stub.gotIdentity.ID, stub.gotRole)
	}
}

func TestQueryExecution_ListHistory_MissingBearer(t *testing.T) {
	router := newQueryExecRouter(&stubQueryExec{})

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodGet, "/query-targets/22/executions", "", ""))

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

// --- cursor-based pagination filter tests ---

func TestQueryExecution_ListHistory_ValidFiltersParsed(t *testing.T) {
	stub := &stubQueryExec{listItems: nil}
	router := newQueryExecRouter(stub)
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodGet,
		"/query-targets/22/executions?status=success&from=2025-01-01T00:00:00Z&to=2025-06-01T00:00:00Z", "", token))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if stub.gotQuery.Status == nil || *stub.gotQuery.Status != model.QueryExecutionSuccess {
		t.Fatalf("status filter not passed: got %v, want success", stub.gotQuery.Status)
	}
	if stub.gotQuery.From == nil {
		t.Fatal("from filter not passed")
	}
	if stub.gotQuery.To == nil {
		t.Fatal("to filter not passed")
	}
}

func TestQueryExecution_ListHistory_ScopedFiltersParsed(t *testing.T) {
	stub := &stubQueryExec{listItems: nil}
	router := newQueryExecRouter(stub)
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodGet,
		"/query-targets/22/executions?database=appdb&clientExecutionId=req-7", "", token))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if stub.gotQuery.Database != "appdb" {
		t.Fatalf("database filter = %q, want appdb", stub.gotQuery.Database)
	}
	if stub.gotQuery.ClientExecutionID != "req-7" {
		t.Fatalf("clientExecutionId filter = %q, want req-7", stub.gotQuery.ClientExecutionID)
	}
}

// WHY: every filter is single-valued fail-closed — a repeated or empty value
// can never silently collapse into one scope.
func TestQueryExecution_ListHistory_ScopedFilterRejections(t *testing.T) {
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)
	cases := map[string]string{
		"empty database":              "/query-targets/22/executions?database=",
		"repeated database":           "/query-targets/22/executions?database=a&database=b",
		"oversized database":          "/query-targets/22/executions?database=" + strings.Repeat("d", model.MaxIdentifierLength+1),
		"empty clientExecutionId":     "/query-targets/22/executions?clientExecutionId=",
		"repeated clientExecutionId":  "/query-targets/22/executions?clientExecutionId=a&clientExecutionId=b",
		"oversized clientExecutionId": "/query-targets/22/executions?clientExecutionId=" + strings.Repeat("k", 65),
		"NUL clientExecutionId":       "/query-targets/22/executions?clientExecutionId=%00",
	}
	for name, path := range cases {
		t.Run(name, func(t *testing.T) {
			router := newQueryExecRouter(&stubQueryExec{})
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, qeRequest(http.MethodGet, path, "", token))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "validation_failed") {
				t.Fatalf("body = %s, want validation_failed", rec.Body.String())
			}
		})
	}
}

func TestQueryExecution_ListHistory_InvalidStatusReturns400(t *testing.T) {
	router := newQueryExecRouter(&stubQueryExec{})
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodGet,
		"/query-targets/22/executions?status=INVALID", "", token))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "validation_failed") {
		t.Fatalf("body = %s, want validation_failed", rec.Body.String())
	}
}

func TestQueryExecution_ListHistory_InvalidTimestampReturns400(t *testing.T) {
	router := newQueryExecRouter(&stubQueryExec{})
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodGet,
		"/query-targets/22/executions?from=not-a-date", "", token))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "validation_failed") {
		t.Fatalf("body = %s, want validation_failed", rec.Body.String())
	}
}

func TestQueryExecution_ListHistory_InvertedTimeWindowReturns400(t *testing.T) {
	router := newQueryExecRouter(&stubQueryExec{})
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	// WHY: from must be before to; an inverted window (from > to) is rejected
	// to prevent confusing empty result sets that look like bugs.
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodGet,
		"/query-targets/22/executions?from=2025-06-01T00:00:00Z&to=2025-01-01T00:00:00Z", "", token))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "validation_failed") {
		t.Fatalf("body = %s, want validation_failed", rec.Body.String())
	}
}

func TestQueryExecution_ListHistory_PageAndCursorReturns400(t *testing.T) {
	router := newQueryExecRouter(&stubQueryExec{})
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	// WHY: page (offset) and cursor (keyset) are mutually exclusive pagination
	// modes. Accepting both would produce ambiguous query semantics.
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodGet,
		"/query-targets/22/executions?page=1&cursor=abc123", "", token))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "validation_failed") {
		t.Fatalf("body = %s, want validation_failed", rec.Body.String())
	}
}

func TestQueryExecution_ListHistory_CursorPassedToService(t *testing.T) {
	cursorVal := "test-cursor-value"
	stub := &stubQueryExec{listItems: nil}
	router := newQueryExecRouter(stub)
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodGet,
		"/query-targets/22/executions?cursor="+cursorVal, "", token))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if stub.gotQuery.Cursor == nil || *stub.gotQuery.Cursor != cursorVal {
		t.Fatalf("cursor not passed: got %v, want %q", stub.gotQuery.Cursor, cursorVal)
	}
}

func TestQueryExecution_ListHistory_DefaultPaginationUsed(t *testing.T) {
	stub := &stubQueryExec{listItems: nil}
	router := newQueryExecRouter(stub)
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodGet,
		"/query-targets/22/executions", "", token))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	// WHY: no ?page= param → cursor-initial mode (Page=0, PageSize=20).
	if stub.gotQuery.Page != 0 || stub.gotQuery.PageSize != 20 {
		t.Fatalf("default pagination = page:%d pageSize:%d, want 0/20", stub.gotQuery.Page, stub.gotQuery.PageSize)
	}
	body := rec.Body.String()
	// WHY: no ?page= param → cursor mode, so pageInfo must be absent.
	if strings.Contains(body, `"pageInfo"`) {
		t.Fatalf("cursor-initial response must not include pageInfo: %s", body)
	}
}

// --- P2: reject explicitly supplied empty filters ---
// WHY: `status=`, `from=`, `to=`, and `cursor=` with empty values are
// ambiguous requests, not absent filters. Treating them as absent would
// silently change the query semantics. They must produce a controlled 400.

func TestQueryExecution_ListHistory_EmptyStatusReturns400(t *testing.T) {
	router := newQueryExecRouter(&stubQueryExec{})
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodGet,
		"/query-targets/22/executions?status=", "", token))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "validation_failed") {
		t.Fatalf("body = %s, want validation_failed", rec.Body.String())
	}
}

func TestQueryExecution_ListHistory_EmptyFromReturns400(t *testing.T) {
	router := newQueryExecRouter(&stubQueryExec{})
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodGet,
		"/query-targets/22/executions?from=", "", token))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "validation_failed") {
		t.Fatalf("body = %s, want validation_failed", rec.Body.String())
	}
}

func TestQueryExecution_ListHistory_EmptyToReturns400(t *testing.T) {
	router := newQueryExecRouter(&stubQueryExec{})
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodGet,
		"/query-targets/22/executions?to=", "", token))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "validation_failed") {
		t.Fatalf("body = %s, want validation_failed", rec.Body.String())
	}
}

func TestQueryExecution_ListHistory_EmptyCursorReturns400(t *testing.T) {
	router := newQueryExecRouter(&stubQueryExec{})
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodGet,
		"/query-targets/22/executions?cursor=", "", token))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "validation_failed") {
		t.Fatalf("body = %s, want validation_failed", rec.Body.String())
	}
}

func TestQueryExecution_ListHistory_EqualTimeWindowReturns400(t *testing.T) {
	router := newQueryExecRouter(&stubQueryExec{})
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	// WHY: from == to is a zero-width window and must be rejected — it
	// would produce an empty result that looks like a bug rather than a
	// validation error.
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodGet,
		"/query-targets/22/executions?from=2025-06-01T00:00:00Z&to=2025-06-01T00:00:00Z", "", token))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "validation_failed") {
		t.Fatalf("body = %s, want validation_failed", rec.Body.String())
	}
}

// --- P2: envelope consistency ---

// TestQueryExecution_ListHistory_CursorEnvelopeShape proves the response
// envelope is internally consistent: cursor mode always includes nextCursor
// (null when no more pages) and never includes pageInfo.
func TestQueryExecution_ListHistory_CursorEnvelopeShape(t *testing.T) {
	items := []model.QueryExecutionRecord{
		{ID: 1, TargetResourceID: 22, ActorUserID: 42, Actor: model.QueryExecutionActor{DisplayName: "Admin"}, Engine: "mysql", StatementDigest: "select 1", StatementPreview: "select 1", Status: model.QueryExecutionSuccess, CreatedAt: qeTestNow},
	}
	stub := &stubQueryExec{listItems: execItems(items...)}
	router := newQueryExecRouter(stub)
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodGet,
		"/query-targets/22/executions", "", token))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// WHY: nextCursor must always be present in cursor mode, even when null.
	if !strings.Contains(body, `"nextCursor"`) {
		t.Fatalf("cursor mode response must include nextCursor: %s", body)
	}
	// WHY: pageInfo must be absent in cursor mode.
	if strings.Contains(body, `"pageInfo"`) {
		t.Fatalf("cursor mode response must not include pageInfo: %s", body)
	}
}

// TestQueryExecution_ListHistory_OffsetEnvelopeShape proves the response
// envelope is internally consistent: offset mode always includes nextCursor
// (null) and pageInfo.
func TestQueryExecution_ListHistory_OffsetEnvelopeShape(t *testing.T) {
	items := []model.QueryExecutionRecord{
		{ID: 1, TargetResourceID: 22, ActorUserID: 42, Actor: model.QueryExecutionActor{DisplayName: "Admin"}, Engine: "mysql", StatementDigest: "select 1", StatementPreview: "select 1", Status: model.QueryExecutionSuccess, CreatedAt: qeTestNow},
	}
	stub := &stubQueryExec{listItems: execItems(items...)}
	router := newQueryExecRouter(stub)
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodGet,
		"/query-targets/22/executions?page=1", "", token))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// WHY: nextCursor must always be present, even in offset mode (null).
	if !strings.Contains(body, `"nextCursor":null`) {
		t.Fatalf("offset mode response must include nextCursor:null: %s", body)
	}
	// WHY: pageInfo must be present in offset mode.
	if !strings.Contains(body, `"pageInfo"`) {
		t.Fatalf("offset mode response must include pageInfo: %s", body)
	}
}

// --- P1: explicit invalid page/pageSize must return 400 and never call the service ---
//
// WHY: the prior parser used r.URL.Query().Get(), which collapses "?page=" (present
// but empty) and "?page=0"/"?page=-1"/"?page=abc" (present but invalid) into the
// "absent" branch, silently selecting cursor-initial mode and dropping pageInfo
// from the response. The public baseline for explicit ?page= was offset pagination
// with pageInfo, so silently switching to cursor mode is a response-shape
// regression. Explicit invalid values must be rejected with a controlled 400 and
// must not reach ListHistory.

func TestQueryExecution_ListHistory_InvalidPageReturns400(t *testing.T) {
	cases := []struct {
		name string
		url  string
	}{
		{"empty", "/query-targets/22/executions?page="},
		{"zero", "/query-targets/22/executions?page=0"},
		{"negative", "/query-targets/22/executions?page=-1"},
		{"non-numeric", "/query-targets/22/executions?page=abc"},
		{"non-integer", "/query-targets/22/executions?page=1.5"},
		{"repeated", "/query-targets/22/executions?page=1&page=2"},
		{"repeated-with-empty", "/query-targets/22/executions?page=1&page="},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubQueryExec{listItems: nil}
			router := newQueryExecRouter(stub)
			token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, qeRequest(http.MethodGet, tc.url, "", token))

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "validation_failed") {
				t.Fatalf("body = %s, want validation_failed", rec.Body.String())
			}
			// WHY: an invalid explicit page must not invoke the service. If it did,
			// the silent cursor-initial fallback would re-emerge and pageInfo would
			// disappear from a request that explicitly asked for offset pagination.
			if stub.listCalled {
				t.Fatalf("ListHistory must not be called for invalid page; gotQuery=%#v", stub.gotQuery)
			}
		})
	}
}

func TestQueryExecution_ListHistory_InvalidPageSizeReturns400(t *testing.T) {
	cases := []struct {
		name string
		url  string
	}{
		{"empty", "/query-targets/22/executions?pageSize="},
		{"zero", "/query-targets/22/executions?pageSize=0"},
		{"negative", "/query-targets/22/executions?pageSize=-1"},
		{"non-numeric", "/query-targets/22/executions?pageSize=abc"},
		{"over-max", "/query-targets/22/executions?pageSize=501"},
		{"non-integer", "/query-targets/22/executions?pageSize=1.5"},
		{"repeated", "/query-targets/22/executions?pageSize=20&pageSize=501"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubQueryExec{listItems: nil}
			router := newQueryExecRouter(stub)
			token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, qeRequest(http.MethodGet, tc.url, "", token))

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "validation_failed") {
				t.Fatalf("body = %s, want validation_failed", rec.Body.String())
			}
			// WHY: pageSize validation must apply in both cursor and offset modes.
			// The service must not see an out-of-range value that NormalizePagination
			// would silently clamp, hiding the client error.
			if stub.listCalled {
				t.Fatalf("ListHistory must not be called for invalid pageSize; gotQuery=%#v", stub.gotQuery)
			}
		})
	}
}

// TestQueryExecution_ListHistory_PageAndCursorConflictPrecedence proves the
// page+cursor conflict message wins over page-value validation: the conflict
// is a more specific diagnosis and keeps the existing 400 contract stable for
// clients that already special-case the "cannot use both" message.
func TestQueryExecution_ListHistory_PageAndCursorConflictPrecedence(t *testing.T) {
	cases := []struct {
		name        string
		url         string
		wantMessage string
	}{
		{"valid-page-plus-cursor", "/query-targets/22/executions?page=1&cursor=abc123", "cannot use both page and cursor parameters"},
		{"invalid-page-plus-cursor", "/query-targets/22/executions?page=abc&cursor=xyz", "cannot use both page and cursor parameters"},
		{"empty-page-plus-cursor", "/query-targets/22/executions?page=&cursor=xyz", "cannot use both page and cursor parameters"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubQueryExec{listItems: nil}
			router := newQueryExecRouter(stub)
			token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, qeRequest(http.MethodGet, tc.url, "", token))

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if !strings.Contains(body, "validation_failed") {
				t.Fatalf("body = %s, want validation_failed", body)
			}
			if !strings.Contains(body, tc.wantMessage) {
				t.Fatalf("body = %s, want message %q (conflict must take precedence over page-value validation)", body, tc.wantMessage)
			}
			if stub.listCalled {
				t.Fatalf("ListHistory must not be called when page+cursor conflict; gotQuery=%#v", stub.gotQuery)
			}
		})
	}
}

// TestQueryExecution_ListHistory_ValidPageStaysOffset proves that a valid
// explicit ?page=N keeps the legacy offset contract (pageInfo present,
// nextCursor null) — the regression being fixed is that invalid pages were
// silently dropping this shape, but valid pages must continue to work.
func TestQueryExecution_ListHistory_ValidPageStaysOffset(t *testing.T) {
	cases := []struct {
		name string
		url  string
		page int
	}{
		{"page-1", "/query-targets/22/executions?page=1", 1},
		{"page-2", "/query-targets/22/executions?page=2", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			items := []model.QueryExecutionRecord{
				{ID: 1, TargetResourceID: 22, ActorUserID: 42, Actor: model.QueryExecutionActor{DisplayName: "Admin"}, Status: model.QueryExecutionSuccess, CreatedAt: qeTestNow},
			}
			stub := &stubQueryExec{listItems: execItems(items...)}
			router := newQueryExecRouter(stub)
			token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, qeRequest(http.MethodGet, tc.url, "", token))

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
			}
			if !stub.listCalled {
				t.Fatal("ListHistory must be called for valid page")
			}
			if stub.gotQuery.Page != tc.page {
				t.Fatalf("service received Page = %d, want %d", stub.gotQuery.Page, tc.page)
			}
			body := rec.Body.String()
			if !strings.Contains(body, `"pageInfo"`) {
				t.Fatalf("offset mode response must include pageInfo: %s", body)
			}
			if !strings.Contains(body, `"nextCursor":null`) {
				t.Fatalf("offset mode response must include nextCursor:null: %s", body)
			}
		})
	}
}

// TestQueryExecution_ListHistory_ValidPageSizeAccepted proves that valid
// pageSize values in [1, MaxPageSize] are passed through verbatim to the
// service, in both cursor and offset modes.
func TestQueryExecution_ListHistory_ValidPageSizeAccepted(t *testing.T) {
	cases := []struct {
		name     string
		url      string
		wantSize int
	}{
		{"cursor-pageSize-1", "/query-targets/22/executions?pageSize=1", 1},
		{"cursor-pageSize-500", "/query-targets/22/executions?pageSize=500", 500},
		{"offset-pageSize-50", "/query-targets/22/executions?page=1&pageSize=50", 50},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubQueryExec{listItems: nil}
			router := newQueryExecRouter(stub)
			token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, qeRequest(http.MethodGet, tc.url, "", token))

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
			}
			if !stub.listCalled {
				t.Fatal("ListHistory must be called for valid pageSize")
			}
			if stub.gotQuery.PageSize != tc.wantSize {
				t.Fatalf("service received PageSize = %d, want %d", stub.gotQuery.PageSize, tc.wantSize)
			}
		})
	}
}

// --- Phase 38S: governed query-result paging contract (RED tests) ---

func TestQueryExecution_Execute_StrictPaginationDecoding_AcceptsPageAndPageSize(t *testing.T) {
	stub := &stubQueryExec{executeResp: model.QueryExecuteResponse{Status: model.QueryExecutionSuccess}}
	router := newQueryExecRouter(stub)
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute",
		`{"statement":"select 1","pagination":{"page":1,"pageSize":10}}`, token))

	if rec.Code != http.StatusOK {
		t.Errorf("handler should accept pagination fields, got %d; body=%s", rec.Code, rec.Body.String())
	}
	if !stub.executeCalled {
		t.Error("Execute must be called for valid pagination")
	}
	if stub.gotPagination == nil {
		t.Fatal("pagination must be passed to service")
	}
	if stub.gotPagination.Page != 1 || stub.gotPagination.PageSize != 10 {
		t.Errorf("pagination = page:%d pageSize:%d, want 1/10", stub.gotPagination.Page, stub.gotPagination.PageSize)
	}
}

func TestQueryExecution_Execute_StrictPaginationDecoding_ValidPageSizes(t *testing.T) {
	cases := []struct {
		name     string
		pageSize int
	}{
		{"size_10", 10},
		{"size_25", 25},
		{"size_50", 50},
		{"size_100", 100},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubQueryExec{executeResp: model.QueryExecuteResponse{Status: model.QueryExecutionSuccess}}
			router := newQueryExecRouter(stub)
			token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

			body := fmt.Sprintf(`{"statement":"select 1","pagination":{"page":1,"pageSize":%d}}`, tc.pageSize)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute", body, token))

			if rec.Code != http.StatusOK {
				t.Errorf("pageSize=%d should be accepted, got %d; body=%s", tc.pageSize, rec.Code, rec.Body.String())
			}
			if stub.gotPagination == nil || stub.gotPagination.PageSize != tc.pageSize {
				t.Errorf("service did not receive pageSize=%d", tc.pageSize)
			}
		})
	}
}

func TestQueryExecution_Execute_StrictPaginationDecoding_RejectsInvalidPage(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"zero_page", `{"statement":"select 1","pagination":{"page":0,"pageSize":10}}`},
		{"negative_page", `{"statement":"select 1","pagination":{"page":-1,"pageSize":10}}`},
		{"fractional_page", `{"statement":"select 1","pagination":{"page":1.5,"pageSize":10}}`},
		{"string_page", `{"statement":"select 1","pagination":{"page":"abc","pageSize":10}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubQueryExec{executeResp: model.QueryExecuteResponse{Status: model.QueryExecutionSuccess}}
			router := newQueryExecRouter(stub)
			token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute", tc.body, token))

			if rec.Code != http.StatusBadRequest {
				t.Errorf("%s should return 400, got %d; body=%s", tc.name, rec.Code, rec.Body.String())
			}
			if stub.executeCalled {
				t.Errorf("%s must not call Execute", tc.name)
			}
		})
	}
}

func TestQueryExecution_Execute_StrictPaginationDecoding_RejectsInvalidPageSize(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"zero_page_size", `{"statement":"select 1","pagination":{"page":1,"pageSize":0}}`},
		{"negative_page_size", `{"statement":"select 1","pagination":{"page":1,"pageSize":-1}}`},
		{"fractional_page_size", `{"statement":"select 1","pagination":{"page":1,"pageSize":1.5}}`},
		{"overflow_page_size", `{"statement":"select 1","pagination":{"page":1,"pageSize":999999999999}}`},
		{"string_page_size", `{"statement":"select 1","pagination":{"page":1,"pageSize":"abc"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubQueryExec{executeResp: model.QueryExecuteResponse{Status: model.QueryExecutionSuccess}}
			router := newQueryExecRouter(stub)
			token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute", tc.body, token))

			if rec.Code != http.StatusBadRequest {
				t.Errorf("%s should return 400, got %d; body=%s", tc.name, rec.Code, rec.Body.String())
			}
			if stub.executeCalled {
				t.Errorf("%s must not call Execute", tc.name)
			}
		})
	}
}

func TestQueryExecution_Execute_StrictPaginationDecoding_RejectsUnknownFields(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"unknown_top_level", `{"statement":"select 1","pagination":{"page":1,"pageSize":10},"bogus":true}`},
		{"unknown_in_pagination", `{"statement":"select 1","pagination":{"page":1,"pageSize":10,"bogus":true}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubQueryExec{executeResp: model.QueryExecuteResponse{Status: model.QueryExecutionSuccess}}
			router := newQueryExecRouter(stub)
			token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute", tc.body, token))

			if rec.Code != http.StatusBadRequest {
				t.Errorf("unknown field must be rejected, got %d; body=%s", rec.Code, rec.Body.String())
			}
			if stub.executeCalled {
				t.Error("Execute must not be called when unknown fields are present")
			}
		})
	}
}

func TestQueryExecution_Execute_StrictPaginationDecoding_RejectsMissingPageWithPageSize(t *testing.T) {
	stub := &stubQueryExec{executeResp: model.QueryExecuteResponse{Status: model.QueryExecutionSuccess}}
	router := newQueryExecRouter(stub)
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute",
		`{"statement":"select 1","pagination":{"pageSize":10}}`, token))

	if rec.Code != http.StatusBadRequest {
		t.Errorf("pageSize without page must return 400, got %d; body=%s", rec.Code, rec.Body.String())
	}
	if stub.executeCalled {
		t.Error("Execute must not be called when page is missing from pagination")
	}
}

func TestQueryExecution_Execute_StrictPaginationDecoding_RejectsOverflowedOffset(t *testing.T) {
	stub := &stubQueryExec{executeResp: model.QueryExecuteResponse{Status: model.QueryExecutionSuccess}}
	router := newQueryExecRouter(stub)
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute",
		`{"statement":"select 1","pagination":{"page":9223372036854775807,"pageSize":2}}`, token))

	if rec.Code != http.StatusBadRequest {
		t.Errorf("overflowed offset must return 400, got %d; body=%s", rec.Code, rec.Body.String())
	}
	if stub.executeCalled {
		t.Error("Execute must not be called when offset overflows")
	}
}

func TestQueryExecution_Execute_ResponseIncludesPaginationEnvelope(t *testing.T) {
	stub := &stubQueryExec{executeResp: model.QueryExecuteResponse{
		Status:   model.QueryExecutionSuccess,
		RowCount: 5,
	}}
	router := newQueryExecRouter(stub)
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute",
		`{"statement":"select 1","pagination":{"page":1,"pageSize":10}}`, token))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, field := range []string{`"page"`, `"pageSize"`, `"hasPreviousPage"`, `"hasNextPage"`} {
		if !strings.Contains(body, field) {
			t.Errorf("response JSON must include %s for pagination; body=%s", field, body)
		}
	}
}

func TestQueryExecution_Execute_PaginationNotIncludedWhenAbsent(t *testing.T) {
	stub := &stubQueryExec{executeResp: model.QueryExecuteResponse{
		Status:   model.QueryExecutionSuccess,
		RowCount: 1,
	}}
	router := newQueryExecRouter(stub)
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute",
		`{"statement":"select 1"}`, token))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, `"pagination"`) {
		t.Errorf("response must not include pagination when request omits it; body=%s", body)
	}
}

func TestQueryExecution_Execute_MetadataStatementWithPaginationAccepted(t *testing.T) {
	stub := &stubQueryExec{executeResp: model.QueryExecuteResponse{
		Status:   model.QueryExecutionSuccess,
		RowCount: 3,
	}}
	router := newQueryExecRouter(stub)
	token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute",
		`{"statement":"show tables","pagination":{"page":1,"pageSize":10}}`, token))

	if rec.Code != http.StatusOK {
		t.Errorf("metadata statement with pagination should be accepted, got %d; body=%s", rec.Code, rec.Body.String())
	}
}

// apply-path disclosure HTTP fixture: real QueryExecutionService so Apply
// failures go through classifyExecutorError into writeQueryExecutionError /
// writeNavigationError. Target 22 matches existing execute-handler URLs.

const applyPathDSN = "rouser:secret-dsn-do-not-leak@tcp(db.internal:3306)/sandbox"

func applyPathTarget() model.QueryTarget {
	return model.QueryTarget{
		ResourceID: 22,
		ConnectionContext: model.QueryTargetConnectionContext{
			Environment: "Staging",
			Engine:      "mysql",
			Host:        "db.internal",
			Port:        3306,
		},
	}
}

type applyPathTargets struct{}

func (applyPathTargets) ListQueryTargets(_ context.Context, q model.QueryTargetListQuery) ([]model.QueryTarget, int, error) {
	t := applyPathTarget()
	if q.TargetID != 0 && q.TargetID != t.ResourceID {
		return nil, 0, nil
	}
	return []model.QueryTarget{t}, 1, nil
}

type applyPathRepo struct{}

func (applyPathRepo) GetCredential(_ context.Context, resourceID uint64, _ string) (model.QueryCredentialMetadata, error) {
	if resourceID != 22 {
		return model.QueryCredentialMetadata{}, fmt.Errorf("unknown resource")
	}
	return model.QueryCredentialMetadata{
		ResourceID:        22,
		Enabled:           true,
		Engine:            "mysql",
		CredentialRef:     "ORDER_MYSQL_RO",
		EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly,
	}, nil
}

func (applyPathRepo) ListExecutions(context.Context, model.QueryExecutionListQuery) ([]model.QueryExecutionListItem, int, error) {
	return nil, 0, nil
}

func (applyPathRepo) InsertAuditEvent(context.Context, uint64, uint64, string, string) error {
	return nil
}

func (applyPathRepo) InsertExecutionWithAudit(_ context.Context, rec model.QueryExecutionRecord, _, _ string) (uint64, error) {
	return rec.ID + 1, nil
}

func (applyPathRepo) QueryEvidencePersistenceFailures() int64 { return 0 }

type applyPathResolver struct{}

func (applyPathResolver) Resolve(_ context.Context, ref string) (string, error) {
	if err := model.ValidateCredentialRef(ref); err != nil {
		return "", err
	}
	return applyPathDSN, nil
}

type applyPathExecutor struct{}

func (applyPathExecutor) Query(context.Context, string, service.GuardedQuery) (service.QueryDatabaseResult, error) {
	return service.QueryDatabaseResult{
		Columns:       []model.QueryResultColumn{{Name: "value", DatabaseType: "BIGINT"}},
		Rows:          [][]any{{int64(1)}},
		RowCount:      1,
		CellTruncated: [][]bool{{false}},
	}, nil
}

func (applyPathExecutor) QueryTemplate(context.Context, string, service.GuardedTemplateStatement) (service.QueryDatabaseResult, error) {
	return service.QueryDatabaseResult{}, nil
}

func (applyPathExecutor) QueryRelatedRecords(context.Context, string, service.RelatedRecordsQueryInput) (service.QueryDatabaseResult, error) {
	return service.QueryDatabaseResult{
		Columns:       []model.QueryResultColumn{{Name: "id", DatabaseType: "BIGINT"}},
		Rows:          [][]any{{int64(100)}},
		RowCount:      1,
		CellTruncated: [][]bool{{false}},
	}, nil
}

type applyPathClock struct{ t time.Time }

func (c applyPathClock) Now() time.Time { return c.t }

type applyPathDisclosure struct{}

func (applyPathDisclosure) Preflight(context.Context, string, uint64, service.GuardedQuery) (service.DisclosurePlan, error) {
	return service.DisclosurePlan{}, nil
}

func (applyPathDisclosure) PreflightRelatedRecords(context.Context, string, uint64, string, string) (service.DisclosurePlan, error) {
	return service.DisclosurePlan{}, nil
}

func (applyPathDisclosure) Apply(service.DisclosurePlan, []model.QueryResultColumn, [][]any) ([]model.QueryResultColumn, [][]any, error) {
	return nil, nil, service.ErrQueryDisclosureBlocked
}

type applyPathInspector struct{}

func (applyPathInspector) ListDatabases(context.Context, string, string, bool, int, int) ([]service.DatabaseSummary, model.PageInfo, error) {
	return nil, model.PageInfo{}, nil
}

func (applyPathInspector) ListObjects(context.Context, string, string, string, string, int, int) ([]service.ObjectSummary, model.PageInfo, error) {
	return nil, model.PageInfo{}, nil
}

func (applyPathInspector) GetObjectDetails(_ context.Context, _ string, _, name, kind string) (*service.ObjectDetail, error) {
	return &service.ObjectDetail{
		Name: name,
		Kind: kind,
		ForeignKeys: []service.FKSummary{
			{
				Name: "fk",
				Columns: []service.FKColumn{{
					Column:           "order_id",
					ReferencedSchema: "db",
					ReferencedTable:  "orders",
					ReferencedColumn: "id",
				}},
			},
		},
	}, nil
}

func (applyPathInspector) GetTableDefinition(context.Context, string, string, string) (*service.TableDefinition, error) {
	return nil, nil
}

func (applyPathInspector) GetRelationshipMap(context.Context, string, string, string) (*service.RelationshipMapResult, error) {
	return nil, nil
}

func newApplyPathBlockedService() *service.QueryExecutionService {
	return service.NewQueryExecutionService(
		applyPathTargets{},
		applyPathRepo{},
		applyPathResolver{},
		applyPathExecutor{},
		service.NewQueryGuard(service.QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}),
		applyPathClock{t: qeTestNow},
		applyPathInspector{},
		applyPathDisclosure{},
	)
}

func TestQueryExecution_Execute_EngineFieldsReachServiceVerbatim(t *testing.T) {
	// WHY: database/schema select a composite connection identity whose
	// required/forbidden semantics depend on the trusted target engine —
	// knowledge the handler does not have. Since T12 the handler applies
	// only engine-agnostic shape validation (ValidateShape) and must carry
	// these fields to the service verbatim: no trimming, no case folding,
	// no rejection. The service then decides — PostgreSQL requires them
	// under the wired capability; MySQL/TiDB keep rejecting them. The
	// fail-closed verdicts live in the service and are covered there and
	// in the real-HTTP integration boundary test.
	cases := []struct {
		name         string
		body         string
		wantDatabase string
		wantSchema   string
	}{
		{"database", `{"statement":"select 1","database":"pgdb"}`, "pgdb", ""},
		{"schema", `{"statement":"select 1","schema":"app"}`, "", "app"},
		{"both", `{"statement":"select 1","database":"pgdb","schema":"app","clientExecutionId":"exec-1"}`, "pgdb", "app"},
		{"verbatim-casing", `{"statement":"select 1","database":" DiscDB ","schema":" App "}`, " DiscDB ", " App "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubQueryExec{}
			router := newQueryExecRouter(stub)
			token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute", tc.body, token))

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
			}
			if !stub.executeCalled {
				t.Fatal("Execute must receive shape-clean engine fields for the service to arbitrate")
			}
			if stub.gotDatabase != tc.wantDatabase || stub.gotSchema != tc.wantSchema {
				t.Fatalf("scope fields = (%q,%q), want verbatim (%q,%q)",
					stub.gotDatabase, stub.gotSchema, tc.wantDatabase, tc.wantSchema)
			}
		})
	}
}

func TestQueryExecution_Execute_StrictJSONBody(t *testing.T) {
	// WHY: the ordinary execute route decodes strictly — duplicate fields,
	// unknown fields, multiple JSON values, malformed types, and explicit
	// nulls where the contract types a scalar are all malformed payloads,
	// never silently coerced. A null clientExecutionId is not an empty key.
	cases := []struct {
		name string
		body string
	}{
		{"duplicate field", `{"statement":"select 1","statement":"select 2"}`},
		{"unknown field", `{"statement":"select 1","actor":"admin"}`},
		{"unknown DSN field", `{"statement":"select 1","dsn":"mysql://x"}`},
		{"multiple JSON values", `{"statement":"select 1"} {"statement":"select 2"}`},
		{"malformed JSON", `{"statement":`},
		{"statement null", `{"statement":null}`},
		{"statement wrong type", `{"statement":123}`},
		{"database null", `{"statement":"select 1","database":null}`},
		{"database wrong type", `{"statement":"select 1","database":42}`},
		{"schema null", `{"statement":"select 1","schema":null}`},
		{"schema wrong type", `{"statement":"select 1","schema":[1]}`},
		{"clientExecutionId null", `{"statement":"select 1","clientExecutionId":null}`},
		{"clientExecutionId wrong type", `{"statement":"select 1","clientExecutionId":42}`},
		{"maxRows null", `{"statement":"select 1","maxRows":null}`},
		{"maxRows wrong type", `{"statement":"select 1","maxRows":"10"}`},
		{"capabilities null", `{"statement":"select 1","capabilities":null}`},
		{"capabilities null member", `{"statement":"select 1","capabilities":["cellTruncated",null]}`},
		{"capabilities non-string member", `{"statement":"select 1","capabilities":[1]}`},
		{"pagination null", `{"statement":"select 1","pagination":null}`},
		{"whole body null", `null`},
		{"non-object body", `[{"statement":"select 1"}]`},
		{"invalid UTF-8 statement", "{\"statement\":\"select 1\xff\"}"},
		{"invalid UTF-8 clientExecutionId", "{\"statement\":\"select 1\",\"clientExecutionId\":\"k\xff\"}"},
		// encoding/json matches struct fields case-insensitively even under
		// DisallowUnknownFields — a case-variant alias is a second unknown
		// field name, not a misspelling the decoder catches.
		{"uppercase key alias over valid key", `{"statement":"select 1","clientExecutionId":"valid","CLIENTEXECUTIONID":""}`},
		{"uppercase-only null key alias", `{"statement":"select 1","CLIENTEXECUTIONID":null}`},
		{"mixed-case duplicate statement", `{"statement":"select 1","Statement":"select 2"}`},
		{"nested pagination alias", `{"statement":"select 1","pagination":{"Page":1,"pageSize":10}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubQueryExec{}
			router := newQueryExecRouter(stub)
			token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute", tc.body, token))

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
			}
			if stub.executeCalled {
				t.Fatal("Execute must not run on a malformed payload")
			}
		})
	}

	// Body-size boundary: a valid object padded to exactly the limit is
	// accepted (whitespace is legal JSON), but one byte over — including a
	// padded object followed by a second JSON value the old limiter would
	// have silently truncated — is a malformed oversized payload.
	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"padded exactly to limit",
			`{"statement":"select 1"}` + strings.Repeat(" ", mysqlExecuteMaxBodyBytes-len(`{"statement":"select 1"}`)),
			http.StatusOK},
		{"one byte over limit",
			`{"statement":"select 1"}` + strings.Repeat(" ", mysqlExecuteMaxBodyBytes-len(`{"statement":"select 1"}`)+1),
			http.StatusBadRequest},
		{"padded to limit plus trailing second JSON",
			`{"statement":"select 1"}` + strings.Repeat(" ", mysqlExecuteMaxBodyBytes-len(`{"statement":"select 1"}`)-len(` {"statement":"select 2"}`)) + ` {"statement":"select 2"}`,
			http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubQueryExec{executeResp: model.QueryExecuteResponse{Status: model.QueryExecutionSuccess}}
			router := newQueryExecRouter(stub)
			token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute", tc.body, token))

			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.want, rec.Body.String())
			}
			if tc.want != http.StatusOK && stub.executeCalled {
				t.Fatal("Execute must not run on a malformed payload")
			}
		})
	}
}

func TestQueryExecution_Execute_BodyLimitAcceptsLegalUnicodeEscapes(t *testing.T) {
	// WHY: MaxStatementLength is a rune bound, but the body limit is measured
	// on wire bytes. A supplementary-plane rune is legal both as raw UTF-8
	// (4 bytes) and as a \uXXXX\uXXXX surrogate escape pair (12 ASCII bytes);
	// the two encodings decode to the identical statement, so the bounded
	// body limit must cover the worst legal encoding — 12 bytes per rune —
	// or a conforming client is rejected purely for how it spelled the JSON.
	emoji := strings.Repeat("😀", 40000)
	statement := "select '" + emoji + "'" // 40009 runes
	if got := utf8.RuneCountInString(statement); got != 40009 {
		t.Fatalf("fixture statement runes = %d, want 40009", got)
	}
	rawBody := `{"statement":"` + statement + `"}`
	// U+1F600 encodes as the UTF-16 surrogate pair D83D DE00 — 12 ASCII bytes
	// of JSON escape per rune.
	escapedBody := `{"statement":"select '` + strings.Repeat(`\ud83d\ude00`, 40000) + `'"}`
	if len(escapedBody) <= 6*model.MaxStatementLength+8192 {
		t.Fatalf("escaped fixture %d bytes must exceed the old 6x bound to prove the defect", len(escapedBody))
	}
	for _, tc := range []struct {
		name string
		body string
	}{
		{"raw utf-8", rawBody},
		{"legal surrogate escapes", escapedBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubQueryExec{executeResp: model.QueryExecuteResponse{Status: model.QueryExecutionSuccess}}
			router := newQueryExecRouter(stub)
			token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute", tc.body, token))

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
			}
			if !stub.executeCalled {
				t.Fatal("Execute must run for a legally encoded statement")
			}
			if stub.gotStatement != statement {
				t.Fatalf("decoded statement differs between encodings (runes=%d)", utf8.RuneCountInString(stub.gotStatement))
			}
		})
	}

	// The 65536-rune legal boundary fully escaped: 786432 bytes of escapes
	// must reach the service; 65537 runes is rejected by the model Validate
	// (runes, not bytes) — it passes the body limit and fails the shape.
	for _, tc := range []struct {
		name  string
		runes int
		want  int
	}{
		{"65536 runes fully escaped", 65536, http.StatusOK},
		{"65537 runes fully escaped", 65537, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"statement":"` + strings.Repeat(`\ud83d\ude00`, tc.runes) + `"}`
			stub := &stubQueryExec{executeResp: model.QueryExecuteResponse{Status: model.QueryExecutionSuccess}}
			router := newQueryExecRouter(stub)
			token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute", body, token))

			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.want, rec.Body.String())
			}
			if stub.executeCalled != (tc.want == http.StatusOK) {
				t.Fatalf("executeCalled = %v, want %v", stub.executeCalled, tc.want == http.StatusOK)
			}
		})
	}

	// A body truly over the new bound — including one padded past it with a
	// trailing second JSON value the reader must not silently truncate — is
	// still a malformed oversized payload.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"over new limit", `{"statement":"select 1"}` + strings.Repeat(" ", mysqlExecuteMaxBodyBytes-len(`{"statement":"select 1"}`)+1)},
		{"over new limit with trailing JSON", `{"statement":"select 1"}` + strings.Repeat(" ", mysqlExecuteMaxBodyBytes-len(`{"statement":"select 1"}`)-len(` {"x":1}`)) + ` {"x":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubQueryExec{}
			router := newQueryExecRouter(stub)
			token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute", tc.body, token))

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
			}
			if stub.executeCalled {
				t.Fatal("Execute must not run on an oversized payload")
			}
		})
	}
}

func TestQueryExecution_Execute_ClientExecutionIDReachesService(t *testing.T) {
	// WHY: clientExecutionId arms the claim protocol — the route must pass
	// the key byte-verbatim to the service, which owns admission. An empty
	// or absent key stays the legacy keyless path.
	for _, tc := range []struct {
		name string
		body string
		key  string
	}{
		{"keyed", `{"statement":"select 1","clientExecutionId":"exec-1"}`, "exec-1"},
		{"empty key is keyless", `{"statement":"select 1","clientExecutionId":""}`, ""},
		{"absent key is keyless", `{"statement":"select 1"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubQueryExec{executeResp: model.QueryExecuteResponse{Status: model.QueryExecutionSuccess}}
			router := newQueryExecRouter(stub)
			token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, qeRequest(http.MethodPost, "/query-targets/22/execute", tc.body, token))

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
			}
			if !stub.executeCalled {
				t.Fatal("Execute must run for a well-formed keyed request")
			}
			if stub.gotClientKey != tc.key {
				t.Fatalf("key passed to service = %q, want %q verbatim", stub.gotClientKey, tc.key)
			}
		})
	}
}

func TestSavedAndNavigationRoutes_StrictJSONBody(t *testing.T) {
	savedURL := "/query-targets/22/saved-statements/7/execute"
	navURL := "/query-targets/9001/related-records"
	navValid := `{"source":{"database":"orders_db","object":"order_items","kind":"table","foreignKey":"fk"},"localValues":["42"]}`

	savedCases := []struct {
		name string
		body string
	}{
		{"case alias Values", `{"Values":{}}`},
		{"duplicate values alias", `{"values":{},"Values":{}}`},
		{"uppercase key alias", `{"clientExecutionId":"k","CLIENTEXECUTIONID":""}`},
		{"nested pagination alias", `{"values":{},"pagination":{"Page":1}}`},
		{"values null", `{"values":null}`},
		{"values scalar", `{"values":"x"}`},
		{"clientExecutionId null", `{"clientExecutionId":null}`},
		{"maxRows null", `{"maxRows":null}`},
		{"pagination null", `{"pagination":null}`},
		{"capabilities null member", `{"capabilities":["cellTruncated",null]}`},
		{"unknown field", `{"statement":"select 1","values":{}}`},
		{"whole body null", `null`},
		{"duplicate field", `{"values":{},"values":{}}`},
	}
	for _, tc := range savedCases {
		t.Run("saved/"+tc.name, func(t *testing.T) {
			stub := &stubQueryExec{}
			router := newTemplateExecRouter(stub)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, qeRequest(http.MethodPost, savedURL, tc.body, templateExecToken(t)))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
			}
			if stub.templateCalled {
				t.Fatal("ExecuteSavedStatement must not run on a malformed payload")
			}
		})
	}

	navCases := []struct {
		name string
		body string
	}{
		{"case alias Source", `{"Source":{"database":"orders_db","object":"o","kind":"table","foreignKey":"f"},"localValues":["1"]}`},
		{"nested source alias", `{"source":{"Database":"orders_db","object":"o","kind":"table","foreignKey":"f"},"localValues":["1"]}`},
		{"unknown source member", `{"source":{"database":"orders_db","object":"o","kind":"table","foreignKey":"f","hint":"x"},"localValues":["1"]}`},
		{"uppercase key alias", navValid[:len(navValid)-1] + `,"clientExecutionId":"k","CLIENTEXECUTIONID":""}`},
		{"source null", `{"source":null,"localValues":["1"]}`},
		{"source database null", `{"source":{"database":null,"object":"o","kind":"table","foreignKey":"f"},"localValues":["1"]}`},
		{"source schema null", `{"source":{"database":"orders_db","schema":null,"object":"o","kind":"table","foreignKey":"f"},"localValues":["1"]}`},
		{"source object null", `{"source":{"database":"orders_db","object":null,"kind":"table","foreignKey":"f"},"localValues":["1"]}`},
		{"source kind null", `{"source":{"database":"orders_db","object":"o","kind":null,"foreignKey":"f"},"localValues":["1"]}`},
		{"source foreignKey null", `{"source":{"database":"orders_db","object":"o","kind":"table","foreignKey":null},"localValues":["1"]}`},
		{"source member wrong type", `{"source":{"database":42,"object":"o","kind":"table","foreignKey":"f"},"localValues":["1"]}`},
		{"localValues null", `{"source":{"database":"orders_db","object":"o","kind":"table","foreignKey":"f"},"localValues":null}`},
		{"localValues null member", `{"source":{"database":"orders_db","object":"o","kind":"table","foreignKey":"f"},"localValues":[null]}`},
		{"localValues non-string member", `{"source":{"database":"orders_db","object":"o","kind":"table","foreignKey":"f"},"localValues":[42]}`},
		{"clientExecutionId null", navValid[:len(navValid)-1] + `,"clientExecutionId":null}`},
		{"maxRows null", navValid[:len(navValid)-1] + `,"maxRows":null}`},
		{"capabilities null member", navValid[:len(navValid)-1] + `,"capabilities":[null]}`},
		{"whole body null", `null`},
		{"duplicate localValues", navValid[:len(navValid)-1] + `,"localValues":["1"]}`},
	}
	for _, tc := range navCases {
		t.Run("nav/"+tc.name, func(t *testing.T) {
			stub := &stubQueryExec{}
			router := newNavRouter(stub)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, qeRequest(http.MethodPost, navURL, tc.body, navBearer(t)))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
			}
			if stub.navCalled {
				t.Fatal("NavigateRelatedRecords must not run on a malformed payload")
			}
		})
	}

	// Positive shape controls: a valid body still reaches each service, and
	// localValues retains its empty-string binding semantics.
	t.Run("nav/valid body reaches service", func(t *testing.T) {
		stub := &stubQueryExec{}
		router := newNavRouter(stub)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, qeRequest(http.MethodPost, navURL, navValid, navBearer(t)))
		if !stub.navCalled {
			t.Fatal("valid navigation body must reach the service")
		}
	})
	t.Run("nav/empty-string member valid", func(t *testing.T) {
		stub := &stubQueryExec{}
		router := newNavRouter(stub)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, qeRequest(http.MethodPost, navURL,
			`{"source":{"database":"orders_db","object":"o","kind":"table","foreignKey":"f"},"localValues":[""]}`, navBearer(t)))
		if !stub.navCalled {
			t.Fatalf("empty-string localValues member stays valid: %d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("saved/missing values reaches service", func(t *testing.T) {
		stub := &stubQueryExec{}
		router := newTemplateExecRouter(stub)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, qeRequest(http.MethodPost, savedURL, `{"clientExecutionId":"k"}`, templateExecToken(t)))
		if !stub.templateCalled {
			t.Fatalf("static saved statement body must reach the service: %d", rec.Code)
		}
	})
}

func TestExecutionRoutes_RejectUnpairedSurrogateEscapes(t *testing.T) {
	// WHY: utf8.Valid sees only raw bytes; encoding/json then lossily maps an
	// unpaired \uXXXX escape to U+FFFD before Validate can inspect it — two
	// different malformed keys would both arrive as the same legal string.
	// The shared pre-decode boundary must reject a lone high surrogate, a
	// lone low surrogate, and a wrongly paired sequence inside any JSON
	// string — before any target lookup, claim, or evidence write.
	execute := "/query-targets/22/execute"
	saved := "/query-targets/22/saved-statements/7/execute"
	nav := "/query-targets/9001/related-records"
	navValid := `{"source":{"database":"orders_db","object":"order_items","kind":"table","foreignKey":"fk"},"localValues":["42"]}`
	navPrefix := navValid[:len(navValid)-1] + ","

	rejects := []struct {
		name string
		url  string
		body string
	}{
		{"execute lone high surrogate in key", execute, `{"statement":"select 1","clientExecutionId":"k\ud800"}`},
		{"execute lone low surrogate in key", execute, `{"statement":"select 1","clientExecutionId":"k\udc00"}`},
		{"execute two high surrogates", execute, `{"statement":"select 1","clientExecutionId":"k\ud800\ud801"}`},
		{"execute high then non-surrogate", execute, `{"statement":"select 1","clientExecutionId":"k\ud800a"}`},
		{"execute high then non-escape", execute, `{"statement":"select 1","clientExecutionId":"k\ud800x"}`},
		{"execute high at string end", execute, `{"statement":"select 1","clientExecutionId":"k\ud800"}`},
		{"execute lone surrogate in statement", execute, `{"statement":"select \ud800"}`},
		{"execute lone surrogate in field name", execute, `{"statement":"select 1","clientExec\ud800utionId":"k"}`},
		{"execute surrogate in capability member", execute, `{"statement":"select 1","capabilities":["cell\ud800"]}`},
		{"saved lone surrogate in key", saved, `{"clientExecutionId":"k\ud800"}`},
		{"saved lone low surrogate in key", saved, `{"clientExecutionId":"k\udc00"}`},
		{"saved lone surrogate in values name", saved, `{"values":{"a\ud800":"1"}}`},
		{"saved lone surrogate in values string", saved, `{"values":{"a":"x\udc00"}}`},
		{"nav lone surrogate in key", nav, navPrefix + `"clientExecutionId":"k\ud800"}`},
		{"nav lone surrogate in localValues", nav, `{"source":{"database":"orders_db","object":"o","kind":"table","foreignKey":"f"},"localValues":["x\ud800"]}`},
		{"nav lone surrogate in source database", nav, `{"source":{"database":"orders\udc00_db","object":"o","kind":"table","foreignKey":"f"},"localValues":["1"]}`},
	}
	for _, tc := range rejects {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			stub := &stubQueryExec{}
			var router http.Handler
			switch tc.url {
			case execute:
				router = newQueryExecRouter(stub)
			case saved:
				router = newTemplateExecRouter(stub)
			default:
				router = newNavRouter(stub)
			}
			token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)
			if tc.url == saved {
				token = templateExecToken(t)
			} else if tc.url == nav {
				token = navBearer(t)
			}

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, qeRequest(http.MethodPost, tc.url, tc.body, token))

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "validation_failed") {
				t.Fatalf("body = %s, want fixed validation_failed without echoed content", rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "ud800") || strings.Contains(rec.Body.String(), "udc00") || strings.Contains(rec.Body.String(), "ud801") {
				t.Fatalf("response must not echo body bytes: %s", rec.Body.String())
			}
			if stub.executeCalled || stub.templateCalled || stub.navCalled {
				t.Fatal("service must not run on a payload with unpaired surrogate escapes")
			}
		})
	}

	// Two distinct malformed keys must not collapse into one accepted value.
	t.Run("distinct malformed keys stay distinct rejections", func(t *testing.T) {
		for _, key := range []string{`k\ud800`, `k\ud801`} {
			stub := &stubQueryExec{}
			router := newQueryExecRouter(stub)
			token := mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, qeRequest(http.MethodPost, execute,
				`{"statement":"select 1","clientExecutionId":"`+key+`"}`, token))
			if rec.Code != http.StatusBadRequest || stub.executeCalled {
				t.Fatalf("malformed key %q must be rejected, not lossily decoded", key)
			}
		}
	})

	// Legal controls: paired surrogates, raw UTF-8, an explicit U+FFFD code
	// point, the literal backslash-u text, CJK, quotes, backslashes, and an
	// exact-case key with a trailing space all keep their existing semantics.
	accepts := []struct {
		name     string
		url      string
		body     string
		wantKey  string // expected decoded clientExecutionId ("" when absent)
		checkNav bool
	}{
		{"paired surrogate escapes", execute, `{"statement":"select 1","clientExecutionId":"k\ud83d\ude00"}`, "k😀", false},
		{"raw utf-8 emoji", execute, `{"statement":"select 1","clientExecutionId":"k😀"}`, "k😀", false},
		{"explicit U+FFFD", execute, `{"statement":"select 1","clientExecutionId":"k\ufffd"}`, "k\uFFFD", false},
		{"literal backslash-u text", execute, `{"statement":"select 1","clientExecutionId":"k\\ud800"}`, `k\ud800`, false},
		{"cjk statement", execute, `{"statement":"select '中文'","clientExecutionId":"k"}`, "k", false},
		{"quotes and backslashes", execute, `{"statement":"select \"a\" \\ 'b'","clientExecutionId":"k"}`, "k", false},
		{"exact key trailing space", execute, `{"statement":"select 1","clientExecutionId":"k "}`, "k ", false},
		{"saved paired escape key", saved, `{"clientExecutionId":"k\ud83d\ude00"}`, "k😀", false},
		{"nav paired escape key", nav, navPrefix + `"clientExecutionId":"k\ud83d\ude00"}`, "k😀", true},
		{"nav utf8 locator", nav, `{"source":{"database":"orders_db","object":"o","kind":"table","foreignKey":"f"},"localValues":["值😀"]}`, "", true},
		{"nav escaped locator pair", nav, `{"source":{"database":"orders_db","object":"o","kind":"table","foreignKey":"f"},"localValues":["\ud83d\ude00"]}`, "", true},
	}
	for _, tc := range accepts {
		t.Run("accept/"+tc.name, func(t *testing.T) {
			stub := &stubQueryExec{}
			var router http.Handler
			var token string
			switch tc.url {
			case execute:
				router = newQueryExecRouter(stub)
				token = mintToken(t, "qe-test-secret", 42, "admin", qeTestNow)
			case saved:
				router = newTemplateExecRouter(stub)
				token = templateExecToken(t)
			default:
				router = newNavRouter(stub)
				token = navBearer(t)
			}

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, qeRequest(http.MethodPost, tc.url, tc.body, token))

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
			}
			switch tc.url {
			case execute:
				if !stub.executeCalled || stub.gotClientKey != tc.wantKey {
					t.Fatalf("key decoded as %q, want %q", stub.gotClientKey, tc.wantKey)
				}
			case saved:
				if !stub.templateCalled || stub.templateReq.ClientExecutionID != tc.wantKey {
					t.Fatalf("saved key decoded as %q, want %q", stub.templateReq.ClientExecutionID, tc.wantKey)
				}
			default:
				if !stub.navCalled || stub.gotNavRequest.ClientExecutionID != tc.wantKey {
					t.Fatalf("nav key decoded as %q, want %q", stub.gotNavRequest.ClientExecutionID, tc.wantKey)
				}
			}
		})
	}
}

func (s *stubQueryExec) DescribePersonalTable(context.Context, model.QueryExecutionIdentity, uint64, model.PersonalTableSchemaQuery) (model.PersonalTableSchemaResponse, error) {
	return model.PersonalTableSchemaResponse{Tables: []model.PersonalSchemaTable{}}, nil
}

func (s *stubQueryExec) BrowseDisclosureCatalog(context.Context, service.AuthenticatedUser, uint64, model.PersonalTableSchemaQuery) (model.PersonalTableSchemaResponse, error) {
	return model.PersonalTableSchemaResponse{Tables: []model.PersonalSchemaTable{}}, nil
}
