package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

var (
	errSQLDraftUnconfirmed       = errors.New("SQL change draft outcome unconfirmed; inspect ControlHub Console before retrying")
	errSQLPrecheckUnconfirmed    = errors.New("SQL change precheck outcome unconfirmed; inspect ControlHub Console before retrying")
	errQueryAccessReqUnconfirmed = errors.New("query access request outcome unconfirmed; inspect ControlHub Console before retrying")
)

type emptyInput struct{}

func (c *client) getMCPCapabilities(ctx context.Context, _ emptyInput) (any, error) {
	var out model.MCPCapabilitiesResponse
	if err := c.getJSON(ctx, "/mcp/capabilities", "", &out); err != nil {
		return nil, err
	}
	if out.GrantedScopes == nil {
		out.GrantedScopes = []model.MachineScope{}
	}
	if out.AllowedActions == nil {
		out.AllowedActions = []model.MCPCapabilityItem{}
	}
	if out.HardDeniedActions == nil {
		out.HardDeniedActions = []model.MCPHardDeniedItem{}
	}
	return out, nil
}

type lintSQLChangeInput struct {
	Engine string `json:"engine"`
	SQL    string `json:"sql"`
}

func (c *client) lintSQLChange(ctx context.Context, in lintSQLChangeInput) (any, error) {
	eng := strings.ToLower(strings.TrimSpace(in.Engine))
	if eng == "" || strings.TrimSpace(in.SQL) == "" {
		return nil, errors.New("engine and sql are required")
	}
	var out model.SQLLintResponse
	if err := c.doRequest(ctx, requestOptions{
		method:        http.MethodPost,
		path:          "/changes/sql-lint",
		body:          model.SQLLintRequest{Engine: eng, SQL: in.SQL},
		out:           &out,
		strict:        true,
		requiredScope: model.MachineScopeSQLChangeDraft,
	}); err != nil {
		return nil, err
	}
	if out.Findings == nil {
		out.Findings = []model.SQLPrecheckFinding{}
	}
	return out, nil
}

func (c *client) createSQLChangeDraft(ctx context.Context, in model.ChangeSQLDraftCreateRequest) (any, error) {
	if err := in.Validate(); err != nil {
		return nil, err
	}
	var out model.ChangeSQLDraftCreateResponse
	if err := c.doRequest(ctx, requestOptions{
		method:         http.MethodPost,
		path:           "/changes/sql-draft",
		body:           in,
		out:            &out,
		strict:         true,
		requiredScope:  model.MachineScopeSQLChangeDraft,
		expectedStatus: http.StatusCreated,
		unconfirmedErr: errSQLDraftUnconfirmed,
	}); err != nil {
		return nil, err
	}
	wantReviewPath := fmt.Sprintf("/changes/%d", out.Change.ID)
	if out.Change.ID == 0 ||
		out.Change.Status != model.ChangeStatusDraft ||
		out.Change.ExecutionKind != model.ChangeExecutionKindManagedSQL ||
		out.Precheck.ID == 0 ||
		out.Precheck.ChangeRequestID != out.Change.ID ||
		out.ReviewPath != wantReviewPath {
		return nil, errSQLDraftUnconfirmed
	}
	return out, nil
}

type runSQLChangePrecheckInput struct {
	ChangeID         uint64  `json:"changeId"`
	Engine           string  `json:"engine"`
	SQL              string  `json:"sql"`
	TargetResourceID *uint64 `json:"targetResourceId,omitempty"`
	Database         *string `json:"database,omitempty"`
	Schema           *string `json:"schema,omitempty"`
}

type sqlPrecheckOutput struct {
	model.ChangeSQLPrecheck
	ReviewPath string `json:"reviewPath"`
}

func (c *client) runSQLChangePrecheck(ctx context.Context, in runSQLChangePrecheckInput) (any, error) {
	if in.ChangeID == 0 {
		return nil, errors.New("changeId must be a positive integer")
	}
	if strings.TrimSpace(in.Engine) == "" || strings.TrimSpace(in.SQL) == "" {
		return nil, errors.New("engine and sql are required")
	}
	body := model.ChangeSQLPrecheckCreateRequest{
		Engine:           strings.ToLower(strings.TrimSpace(in.Engine)),
		SQL:              in.SQL,
		TargetResourceID: in.TargetResourceID,
		Database:         in.Database,
		Schema:           in.Schema,
	}
	var out model.ChangeSQLPrecheck
	if err := c.doRequest(ctx, requestOptions{
		method:         http.MethodPost,
		path:           fmt.Sprintf("/changes/%d/sql-prechecks", in.ChangeID),
		body:           body,
		out:            &out,
		strict:         true,
		requiredScope:  model.MachineScopeSQLChangeDraft,
		expectedStatus: http.StatusCreated,
		unconfirmedErr: errSQLPrecheckUnconfirmed,
	}); err != nil {
		return nil, err
	}
	if out.ID == 0 || out.ChangeRequestID != in.ChangeID {
		return nil, errSQLPrecheckUnconfirmed
	}
	return sqlPrecheckOutput{
		ChangeSQLPrecheck: out,
		ReviewPath:        fmt.Sprintf("/changes/%d", in.ChangeID),
	}, nil
}

func (c *client) diffDatabaseSchema(ctx context.Context, in model.SchemaDiffRequest) (any, error) {
	if err := in.Validate(); err != nil {
		return nil, err
	}
	var out model.SchemaDiffResponse
	if err := c.doRequest(ctx, requestOptions{
		method:        http.MethodPost,
		path:          "/query/schema-diff",
		body:          in,
		out:           &out,
		strict:        true,
		requiredScope: model.MachineScopeSQLChangeDraft,
	}); err != nil {
		return nil, err
	}
	return out, nil
}

type explainColumnMaskingInput struct {
	TargetResourceID uint64 `json:"targetResourceId"`
	DatabaseName     string `json:"databaseName"`
	SchemaName       string `json:"schemaName,omitempty"`
	TableName        string `json:"tableName"`
}

func (c *client) explainColumnMasking(ctx context.Context, in explainColumnMaskingInput) (any, error) {
	if in.TargetResourceID == 0 || strings.TrimSpace(in.DatabaseName) == "" || strings.TrimSpace(in.TableName) == "" {
		return nil, errors.New("targetResourceId, databaseName, and tableName are required")
	}
	q := url.Values{
		"targetResourceId": {strconv.FormatUint(in.TargetResourceID, 10)},
		"databaseName":     {strings.TrimSpace(in.DatabaseName)},
		"tableName":        {strings.TrimSpace(in.TableName)},
	}
	if s := strings.TrimSpace(in.SchemaName); s != "" {
		q.Set("schemaName", s)
	}
	var out model.DisclosureExplainResponse
	if err := c.getJSON(ctx, "/query/disclosure-explain?"+q.Encode(), model.MachineScopeGovernedSelect, &out); err != nil {
		return nil, err
	}
	if out.Columns == nil {
		out.Columns = []model.DisclosureExplainColumn{}
	}
	return out, nil
}

type listMyQueryAccessRequestsInput struct {
	Status           string `json:"status,omitempty"`
	Kind             string `json:"kind,omitempty"`
	TargetResourceID uint64 `json:"targetResourceId,omitempty"`
}

func (c *client) listMyQueryAccessRequests(ctx context.Context, in listMyQueryAccessRequestsInput) (any, error) {
	q := url.Values{"scope": {"mine"}}
	if st := strings.TrimSpace(in.Status); st != "" {
		q.Set("status", st)
	}
	if k := strings.TrimSpace(in.Kind); k != "" {
		q.Set("kind", k)
	}
	if in.TargetResourceID > 0 {
		q.Set("targetResourceId", strconv.FormatUint(in.TargetResourceID, 10))
	}
	var out model.QueryAccessRequestListResponse
	if err := c.getJSON(ctx, "/query-access-requests?"+q.Encode(), model.MachineScopeQueryAccessRequest, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []model.QueryAccessRequest{}
	}
	return out, nil
}

type requestQueryAccessInput struct {
	TargetResourceID         uint64 `json:"targetResourceId"`
	DatabaseName             string `json:"databaseName,omitempty"`
	Reason                   string `json:"reason"`
	RequestedDurationMinutes int    `json:"requestedDurationMinutes"`
}

type queryAccessRequestOutput struct {
	model.QueryAccessRequest
	ReviewPath string `json:"reviewPath"`
}

func (c *client) requestQueryAccess(ctx context.Context, in requestQueryAccessInput) (any, error) {
	if in.TargetResourceID == 0 || strings.TrimSpace(in.Reason) == "" {
		return nil, errors.New("targetResourceId and reason are required")
	}
	if !model.IsAllowedQueryAccessDuration(in.RequestedDurationMinutes) {
		return nil, errors.New("requestedDurationMinutes must be 60, 240, or 1440")
	}
	body := model.QueryAccessRequestCreateInput{
		Kind:                     model.QueryAccessRequestKindTargetAccess,
		TargetResourceID:         in.TargetResourceID,
		DatabaseName:             strings.TrimSpace(in.DatabaseName),
		Reason:                   strings.TrimSpace(in.Reason),
		RequestedDurationMinutes: in.RequestedDurationMinutes,
	}
	var out model.QueryAccessRequest
	if err := c.doRequest(ctx, requestOptions{
		method:         http.MethodPost,
		path:           "/query-access-requests",
		body:           body,
		out:            &out,
		strict:         true,
		requiredScope:  model.MachineScopeQueryAccessRequest,
		expectedStatus: http.StatusCreated,
		unconfirmedErr: errQueryAccessReqUnconfirmed,
	}); err != nil {
		return nil, err
	}
	if out.ID == 0 || out.Status != model.QueryAccessRequestStatusPending {
		return nil, errQueryAccessReqUnconfirmed
	}
	return queryAccessRequestOutput{
		QueryAccessRequest: out,
		ReviewPath:         "/query-access-requests",
	}, nil
}
