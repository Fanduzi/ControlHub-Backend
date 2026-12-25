package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
)

const (
	maxSREListPageSize = 50
	defaultSREPageSize = 20
)

func normalizeSREPage(page, pageSize int) (int, int, error) {
	if page == 0 {
		page = 1
	}
	if page < 1 || page > model.MaxPage {
		return 0, 0, errors.New("invalid page")
	}
	if pageSize == 0 {
		pageSize = defaultSREPageSize
	}
	if pageSize < 1 || pageSize > maxSREListPageSize {
		return 0, 0, errors.New("pageSize must be between 1 and 50")
	}
	return page, pageSize, nil
}

func sanitizeSRESearch(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s != "" && (len(s) > maxResourceSearchLength || !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0) {
		return "", errors.New("invalid search filter")
	}
	return s, nil
}

type listIncidentsInput struct {
	Status        string `json:"status,omitempty"`
	Severity      string `json:"severity,omitempty"`
	TeamID        uint64 `json:"teamId,omitempty"`
	EnvironmentID uint64 `json:"environmentId,omitempty"`
	ResourceID    uint64 `json:"resourceId,omitempty"`
	Query         string `json:"q,omitempty"`
	Page          int    `json:"page,omitempty"`
	PageSize      int    `json:"pageSize,omitempty"`
}

func (c *client) listIncidents(ctx context.Context, in listIncidentsInput) (any, error) {
	page, pageSize, err := normalizeSREPage(in.Page, in.PageSize)
	if err != nil {
		return nil, err
	}
	q := url.Values{"page": {strconv.Itoa(page)}, "pageSize": {strconv.Itoa(pageSize)}}
	if status := strings.TrimSpace(in.Status); status != "" {
		st, err := model.ValidateIncidentStatus(status)
		if err != nil {
			return nil, err
		}
		q.Set("status", st)
	}
	if sev := strings.TrimSpace(in.Severity); sev != "" {
		sv, err := model.ValidateIncidentSeverity(sev)
		if err != nil {
			return nil, err
		}
		q.Set("severity", sv)
	}
	if in.TeamID > 0 {
		q.Set("teamId", strconv.FormatUint(in.TeamID, 10))
	}
	if in.EnvironmentID > 0 {
		q.Set("environmentId", strconv.FormatUint(in.EnvironmentID, 10))
	}
	if in.ResourceID > 0 {
		q.Set("resourceId", strconv.FormatUint(in.ResourceID, 10))
	}
	if search, err := sanitizeSRESearch(in.Query); err != nil {
		return nil, err
	} else if search != "" {
		q.Set("q", search)
	}

	var out model.IncidentListResponse
	if err := c.getJSON(ctx, "/incidents?"+q.Encode(), model.MachineScopeOpsRead, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []model.Incident{}
	}
	return out, nil
}

type getIncidentInput struct {
	IncidentID uint64 `json:"incidentId"`
}

type incidentDetailOutput struct {
	model.IncidentDetail
	ReviewPath string `json:"reviewPath"`
}

func (c *client) getIncident(ctx context.Context, in getIncidentInput) (any, error) {
	if in.IncidentID == 0 {
		return nil, errors.New("incidentId must be a positive integer")
	}
	var out model.IncidentDetail
	if err := c.getJSON(ctx, fmt.Sprintf("/incidents/%d", in.IncidentID), model.MachineScopeOpsRead, &out); err != nil {
		return nil, err
	}
	if out.Incident.ID != in.IncidentID {
		return nil, errors.New("unexpected incident detail response")
	}
	return incidentDetailOutput{
		IncidentDetail: out,
		ReviewPath:     fmt.Sprintf("/incidents/%d", out.Incident.ID),
	}, nil
}

type getIncidentForensicsInput struct {
	IncidentID uint64  `json:"incidentId"`
	SnapshotID *uint64 `json:"snapshotId,omitempty"`
}

type incidentForensicsOutput struct {
	model.IncidentForensicsResponse
	ReviewPath string `json:"reviewPath"`
}

func (c *client) getIncidentForensics(ctx context.Context, in getIncidentForensicsInput) (any, error) {
	if in.IncidentID == 0 {
		return nil, errors.New("incidentId must be a positive integer")
	}
	path := fmt.Sprintf("/incidents/%d/forensics", in.IncidentID)
	if in.SnapshotID != nil {
		if *in.SnapshotID == 0 {
			return nil, errors.New("snapshotId must be a positive integer")
		}
		path += "?snapshotId=" + strconv.FormatUint(*in.SnapshotID, 10)
	}
	var out model.IncidentForensicsResponse
	if err := c.getJSON(ctx, path, model.MachineScopeOpsRead, &out); err != nil {
		return nil, err
	}
	if out.IncidentID != in.IncidentID {
		return nil, errors.New("unexpected incident forensics response")
	}
	if out.History == nil {
		out.History = []model.IncidentForensicsHistoryItem{}
	}
	return incidentForensicsOutput{
		IncidentForensicsResponse: out,
		ReviewPath:                fmt.Sprintf("/incidents/%d", in.IncidentID),
	}, nil
}

type getDBWorkloadAttributionInput struct {
	ResourceID uint64  `json:"resourceId"`
	Window     *string `json:"window,omitempty"`
	Op         *string `json:"op,omitempty"`
	Metric     *string `json:"metric,omitempty"`
	Table      *string `json:"table,omitempty"`
	Limit      *int    `json:"limit,omitempty"`
}

type dbWorkloadAttributionOutput struct {
	model.DBWorkloadAttributionResponse
	ReviewPath string `json:"reviewPath"`
}

func (c *client) getDBWorkloadAttribution(ctx context.Context, in getDBWorkloadAttributionInput) (any, error) {
	if in.ResourceID == 0 {
		return nil, errors.New("resourceId must be a positive integer")
	}
	q := url.Values{}
	if in.Window != nil {
		win := strings.ToLower(strings.TrimSpace(*in.Window))
		switch win {
		case model.DBWorkloadWindow15m, model.DBWorkloadWindow1h, model.DBWorkloadWindow6h, model.DBWorkloadWindow24h:
			q.Set("window", win)
		default:
			return nil, errors.New("window must be one of 15m, 1h, 6h, or 24h")
		}
	}
	if in.Op != nil {
		op := strings.TrimSpace(*in.Op)
		if op == "" {
			return nil, errors.New("op must be one of all, write, delete, update, insert, or select")
		}
		v, err := model.ValidateDBWorkloadOp(op)
		if err != nil {
			return nil, err
		}
		q.Set("op", v)
	}
	if in.Metric != nil {
		metric := strings.TrimSpace(*in.Metric)
		if metric == "" {
			return nil, errors.New("metric must be one of rows_affected, qps, latency_ms, or rows_examined")
		}
		v, err := model.ValidateDBWorkloadMetric(metric)
		if err != nil {
			return nil, err
		}
		q.Set("metric", v)
	}
	if in.Table != nil {
		tbl := strings.TrimSpace(*in.Table)
		if tbl == "" || utf8.RuneCountInString(tbl) > model.MaxDBWorkloadTableFilter || !utf8.ValidString(tbl) {
			return nil, errors.New("invalid table filter")
		}
		for _, r := range tbl {
			if r < 0x20 || r == 0x7f {
				return nil, errors.New("invalid table filter")
			}
		}
		q.Set("table", tbl)
	}
	if in.Limit != nil {
		if *in.Limit < 1 || *in.Limit > model.MaxDBWorkloadLimit {
			return nil, errors.New("limit must be between 1 and 50")
		}
		q.Set("limit", strconv.Itoa(*in.Limit))
	}

	path := fmt.Sprintf("/databases/%d/workload", in.ResourceID)
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var out model.DBWorkloadAttributionResponse
	if err := c.getJSON(ctx, path, model.MachineScopeOpsRead, &out); err != nil {
		return nil, err
	}
	if out.ResourceID != in.ResourceID {
		return nil, errors.New("unexpected database workload attribution response")
	}
	return dbWorkloadAttributionOutput{
		DBWorkloadAttributionResponse: out,
		ReviewPath:                    fmt.Sprintf("/databases/%d/diagnostics?tab=workload", in.ResourceID),
	}, nil
}

type getDBHealthProfileInput struct {
	ResourceID uint64 `json:"resourceId"`
}

func (in *getDBHealthProfileInput) UnmarshalJSON(data []byte) error {
	if err := rejectExplicitNullJSONFields(data); err != nil {
		return err
	}
	type alias getDBHealthProfileInput
	var a alias
	if err := decodeStrictToolObject(data, &a); err != nil {
		return err
	}
	*in = getDBHealthProfileInput(a)
	return nil
}

type dbHealthProfileOutput struct {
	model.DBHealthProfileResponse
	ReviewPath string `json:"reviewPath"`
}

func (c *client) getDBHealthProfile(ctx context.Context, in getDBHealthProfileInput) (any, error) {
	if in.ResourceID == 0 {
		return nil, errors.New("resourceId must be a positive integer")
	}
	var out model.DBHealthProfileResponse
	if err := c.getJSON(ctx, fmt.Sprintf("/databases/%d/health-profile", in.ResourceID), model.MachineScopeOpsRead, &out); err != nil {
		return nil, err
	}
	if out.ResourceID != in.ResourceID {
		return nil, errors.New("unexpected database health profile response")
	}
	model.NormalizeDBHealthProfileResponse(&out)
	return dbHealthProfileOutput{
		DBHealthProfileResponse: out,
		ReviewPath:              fmt.Sprintf("/databases/%d/diagnostics?tab=health", in.ResourceID),
	}, nil
}

type getTableLifecycleTimelineInput struct {
	ResourceID uint64  `json:"resourceId"`
	Database   *string `json:"database,omitempty"`
	Table      string  `json:"table"`
	Days       *int    `json:"days,omitempty"`
	EventType  *string `json:"eventType,omitempty"`
}

func (in *getTableLifecycleTimelineInput) UnmarshalJSON(data []byte) error {
	if err := rejectExplicitNullJSONFields(data); err != nil {
		return err
	}
	type alias getTableLifecycleTimelineInput
	var a alias
	if err := decodeStrictToolObject(data, &a); err != nil {
		return err
	}
	*in = getTableLifecycleTimelineInput(a)
	return nil
}

// rejectExplicitNullJSONFields inspects every top-level JSON object key in data
// and rejects any key whose raw JSON value is literally "null" (including
// duplicate keys), distinguishing omitted optional arguments from explicit null.
func rejectExplicitNullJSONFields(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return errors.New("tool arguments must be a JSON object")
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := keyTok.(string)
		if !ok {
			return errors.New("invalid JSON object key")
		}
		var rawVal json.RawMessage
		if err := dec.Decode(&rawVal); err != nil {
			return err
		}
		if bytes.Equal(bytes.TrimSpace(rawVal), []byte("null")) {
			return fmt.Errorf("%s must not be null", key)
		}
	}
	if _, err := dec.Token(); err != nil {
		return err
	}
	return nil
}

func decodeStrictToolObject(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return errors.New("invalid tool arguments")
	}
	return nil
}

type dbTableLifecycleOutput struct {
	model.DBTableLifecycleResponse
	ReviewPath string `json:"reviewPath"`
}

func (c *client) getTableLifecycleTimeline(ctx context.Context, in getTableLifecycleTimelineInput) (any, error) {
	if in.ResourceID == 0 {
		return nil, errors.New("resourceId must be a positive integer")
	}
	tbl := strings.TrimSpace(in.Table)
	if tbl == "" || utf8.RuneCountInString(tbl) > model.MaxLifecycleIdentLen || !utf8.ValidString(tbl) {
		return nil, errors.New("table must be a non-empty identifier of at most 128 characters")
	}
	for _, r := range tbl {
		if r < 0x20 || r == 0x7f {
			return nil, errors.New("table contains invalid control characters")
		}
	}

	q := url.Values{}
	q.Set("table", tbl)

	reviewDB := ""
	if in.Database != nil {
		dbName := strings.TrimSpace(*in.Database)
		if dbName == "" || utf8.RuneCountInString(dbName) > model.MaxLifecycleIdentLen || !utf8.ValidString(dbName) {
			return nil, errors.New("database must be a non-empty identifier of at most 128 characters when specified")
		}
		for _, r := range dbName {
			if r < 0x20 || r == 0x7f {
				return nil, errors.New("database contains invalid control characters")
			}
		}
		q.Set("database", dbName)
		reviewDB = dbName
	}
	if in.Days != nil {
		if *in.Days < model.MinDBTableLifecycleDays || *in.Days > model.MaxDBTableLifecycleDays {
			return nil, errors.New("days must be between 1 and 90")
		}
		q.Set("days", strconv.Itoa(*in.Days))
	}
	if in.EventType != nil {
		et := strings.TrimSpace(*in.EventType)
		v, err := model.ValidateDBLifecycleEventType(et)
		if err != nil {
			return nil, err
		}
		q.Set("eventType", v)
	}

	path := fmt.Sprintf("/databases/%d/tables/lifecycle?%s", in.ResourceID, q.Encode())
	var out model.DBTableLifecycleResponse
	if err := c.getJSON(ctx, path, model.MachineScopeOpsRead, &out); err != nil {
		return nil, err
	}
	if out.ResourceID != in.ResourceID {
		return nil, errors.New("unexpected table lifecycle timeline response")
	}
	model.NormalizeDBTableLifecycleResponse(&out)

	rq := url.Values{}
	rq.Set("targetId", strconv.FormatUint(in.ResourceID, 10))
	if out.DatabaseName != "" {
		rq.Set("database", out.DatabaseName)
	} else if reviewDB != "" {
		rq.Set("database", reviewDB)
	}
	rq.Set("table", tbl)
	rq.Set("panel", "lifecycle")

	return dbTableLifecycleOutput{
		DBTableLifecycleResponse: out,
		ReviewPath:               "/databases/dictionary?" + rq.Encode(),
	}, nil
}

type getDBMaintenanceStatusInput struct {
	ResourceID uint64 `json:"resourceId"`
}

type dbMaintenanceStatusOutput struct {
	model.DBClusterMaintenanceLockResponse
	ReviewPath string `json:"reviewPath"`
}

func (c *client) getDBMaintenanceStatus(ctx context.Context, in getDBMaintenanceStatusInput) (any, error) {
	if in.ResourceID == 0 {
		return nil, errors.New("resourceId must be a positive integer")
	}
	path := fmt.Sprintf("/databases/%d/maintenance-lock", in.ResourceID)
	var out model.DBClusterMaintenanceLockResponse
	if err := c.getJSON(ctx, path, model.MachineScopeOpsRead, &out); err != nil {
		return nil, err
	}
	if out.ResourceID != in.ResourceID {
		return nil, errors.New("unexpected database maintenance status response")
	}
	if out.MemberResourceIDs == nil {
		out.MemberResourceIDs = []uint64{}
	}
	return dbMaintenanceStatusOutput{
		DBClusterMaintenanceLockResponse: out,
		ReviewPath:                       fmt.Sprintf("/databases/%d/diagnostics?tab=maintenance", in.ResourceID),
	}, nil
}

type getBlastRadiusInput struct {
	ResourceID uint64 `json:"resourceId"`
	Depth      int    `json:"depth,omitempty"`
}

type blastRadiusOutput struct {
	model.BlastRadiusResponse
	ReviewPath string `json:"reviewPath"`
}

func (c *client) getBlastRadius(ctx context.Context, in getBlastRadiusInput) (any, error) {
	if in.ResourceID == 0 {
		return nil, errors.New("resourceId must be a positive integer")
	}
	if in.Depth < 0 || in.Depth > maxTopologyDepth {
		return nil, errors.New("depth must be between 1 and 32")
	}
	path := fmt.Sprintf("/resources/%d/blast-radius", in.ResourceID)
	if in.Depth > 0 {
		path += "?depth=" + strconv.Itoa(in.Depth)
	}
	var out model.BlastRadiusResponse
	if err := c.getJSON(ctx, path, model.MachineScopeRelationsRead, &out); err != nil {
		return nil, err
	}
	if out.RootResourceID != in.ResourceID {
		return nil, errors.New("unexpected blast radius response")
	}
	return blastRadiusOutput{
		BlastRadiusResponse: out,
		ReviewPath:          fmt.Sprintf("/resources/%d", in.ResourceID),
	}, nil
}

type listChangesInput struct {
	Status        string `json:"status,omitempty"`
	RiskLevel     string `json:"riskLevel,omitempty"`
	ChangeType    string `json:"changeType,omitempty"`
	TeamID        uint64 `json:"teamId,omitempty"`
	EnvironmentID uint64 `json:"environmentId,omitempty"`
	ResourceID    uint64 `json:"resourceId,omitempty"`
	IncidentID    uint64 `json:"incidentId,omitempty"`
	Query         string `json:"q,omitempty"`
	Page          int    `json:"page,omitempty"`
	PageSize      int    `json:"pageSize,omitempty"`
}

func (c *client) listChanges(ctx context.Context, in listChangesInput) (any, error) {
	page, pageSize, err := normalizeSREPage(in.Page, in.PageSize)
	if err != nil {
		return nil, err
	}
	q := url.Values{"page": {strconv.Itoa(page)}, "pageSize": {strconv.Itoa(pageSize)}}
	if status := strings.TrimSpace(in.Status); status != "" {
		st, err := model.ValidateChangeStatus(status)
		if err != nil {
			return nil, err
		}
		q.Set("status", st)
	}
	if risk := strings.TrimSpace(in.RiskLevel); risk != "" {
		rl, err := model.ValidateChangeRiskLevel(risk)
		if err != nil {
			return nil, err
		}
		q.Set("riskLevel", rl)
	}
	if ct := strings.TrimSpace(in.ChangeType); ct != "" {
		v, err := model.ValidateChangeType(ct)
		if err != nil {
			return nil, err
		}
		q.Set("changeType", v)
	}
	if in.TeamID > 0 {
		q.Set("teamId", strconv.FormatUint(in.TeamID, 10))
	}
	if in.EnvironmentID > 0 {
		q.Set("environmentId", strconv.FormatUint(in.EnvironmentID, 10))
	}
	if in.ResourceID > 0 {
		q.Set("resourceId", strconv.FormatUint(in.ResourceID, 10))
	}
	if in.IncidentID > 0 {
		q.Set("incidentId", strconv.FormatUint(in.IncidentID, 10))
	}
	if search, err := sanitizeSRESearch(in.Query); err != nil {
		return nil, err
	} else if search != "" {
		q.Set("q", search)
	}

	var out model.ChangeRequestListResponse
	if err := c.getJSON(ctx, "/changes?"+q.Encode(), model.MachineScopeOpsRead, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []model.ChangeRequest{}
	}
	return out, nil
}

type getChangeInput struct {
	ChangeID uint64 `json:"changeId"`
}

type changeDetailOutput struct {
	model.ChangeRequest
	ReviewPath string `json:"reviewPath"`
}

func (c *client) getChange(ctx context.Context, in getChangeInput) (any, error) {
	if in.ChangeID == 0 {
		return nil, errors.New("changeId must be a positive integer")
	}
	var out model.ChangeRequest
	if err := c.getJSON(ctx, fmt.Sprintf("/changes/%d", in.ChangeID), model.MachineScopeOpsRead, &out); err != nil {
		return nil, err
	}
	if out.ID != in.ChangeID {
		return nil, errors.New("unexpected change response")
	}
	return changeDetailOutput{
		ChangeRequest: out,
		ReviewPath:    fmt.Sprintf("/changes/%d", out.ID),
	}, nil
}

type runChangePreflightInput struct {
	ChangeID uint64 `json:"changeId"`
}

func (in *runChangePreflightInput) UnmarshalJSON(data []byte) error {
	if err := rejectExplicitNullJSONFields(data); err != nil {
		return err
	}
	type alias runChangePreflightInput
	var a alias
	if err := decodeStrictToolObject(data, &a); err != nil {
		return err
	}
	*in = runChangePreflightInput(a)
	return nil
}

type changePreflightOutput struct {
	model.ChangePreflightResult
	ReviewPath string `json:"reviewPath"`
}

func (c *client) runChangePreflight(ctx context.Context, in runChangePreflightInput) (any, error) {
	if in.ChangeID == 0 {
		return nil, errors.New("changeId must be a positive integer")
	}
	var out model.ChangePreflightResult
	if err := c.getJSON(ctx, fmt.Sprintf("/changes/%d/preflight", in.ChangeID), model.MachineScopeOpsRead, &out); err != nil {
		return nil, err
	}
	if out.ChangeRequestID != in.ChangeID {
		return nil, errors.New("unexpected change preflight response")
	}
	if out.Checks == nil {
		out.Checks = []model.ChangePreflightCheckItem{}
	}
	if out.AffectedOwners == nil {
		out.AffectedOwners = []model.ChangePreflightAffectedOwner{}
	}
	return changePreflightOutput{
		ChangePreflightResult: out,
		ReviewPath:            fmt.Sprintf("/changes/%d", out.ChangeRequestID),
	}, nil
}

type listGovernanceWindowsInput struct {
	WindowKind    string `json:"windowKind,omitempty"`
	ActiveOnly    bool   `json:"activeOnly,omitempty"`
	EnvironmentID uint64 `json:"environmentId,omitempty"`
	TeamID        uint64 `json:"teamId,omitempty"`
	ResourceID    uint64 `json:"resourceId,omitempty"`
}

func (c *client) listGovernanceWindows(ctx context.Context, in listGovernanceWindowsInput) (any, error) {
	q := url.Values{}
	if kind := strings.TrimSpace(in.WindowKind); kind != "" {
		v, err := model.ValidateGovernanceWindowKind(kind)
		if err != nil {
			return nil, err
		}
		q.Set("windowKind", v)
	}
	if in.ActiveOnly {
		q.Set("activeOnly", "true")
	}
	if in.EnvironmentID > 0 {
		q.Set("environmentId", strconv.FormatUint(in.EnvironmentID, 10))
	}
	if in.TeamID > 0 {
		q.Set("teamId", strconv.FormatUint(in.TeamID, 10))
	}
	if in.ResourceID > 0 {
		q.Set("resourceId", strconv.FormatUint(in.ResourceID, 10))
	}
	path := "/governance-windows"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var out model.GovernanceWindowListResponse
	if err := c.getJSON(ctx, path, model.MachineScopeOpsRead, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []model.GovernanceWindow{}
	}
	return out, nil
}

type listRunbooksInput struct {
	Status        string `json:"status,omitempty"`
	ActionKind    string `json:"actionKind,omitempty"`
	RuleKey       string `json:"ruleKey,omitempty"`
	ResourceType  string `json:"resourceType,omitempty"`
	TeamID        uint64 `json:"teamId,omitempty"`
	EnvironmentID uint64 `json:"environmentId,omitempty"`
	Query         string `json:"q,omitempty"`
	Page          int    `json:"page,omitempty"`
	PageSize      int    `json:"pageSize,omitempty"`
}

func (c *client) listRunbooks(ctx context.Context, in listRunbooksInput) (any, error) {
	page, pageSize, err := normalizeSREPage(in.Page, in.PageSize)
	if err != nil {
		return nil, err
	}
	q := url.Values{"page": {strconv.Itoa(page)}, "pageSize": {strconv.Itoa(pageSize)}}
	if status := strings.TrimSpace(in.Status); status != "" {
		st, err := model.ValidateRunbookStatus(status)
		if err != nil {
			return nil, err
		}
		q.Set("status", st)
	}
	if ak := strings.TrimSpace(in.ActionKind); ak != "" {
		v, err := model.ValidateRunbookActionKind(ak)
		if err != nil {
			return nil, err
		}
		q.Set("actionKind", v)
	}
	if rk := strings.TrimSpace(in.RuleKey); rk != "" {
		if len(rk) > 64 || !utf8.ValidString(rk) || strings.IndexByte(rk, 0) >= 0 {
			return nil, errors.New("invalid ruleKey")
		}
		q.Set("ruleKey", rk)
	}
	if rt := strings.TrimSpace(in.ResourceType); rt != "" {
		if model.ResourceType(rt).Validate() != nil {
			return nil, errors.New("invalid resourceType")
		}
		q.Set("resourceType", rt)
	}
	if in.TeamID > 0 {
		q.Set("teamId", strconv.FormatUint(in.TeamID, 10))
	}
	if in.EnvironmentID > 0 {
		q.Set("environmentId", strconv.FormatUint(in.EnvironmentID, 10))
	}
	if search, err := sanitizeSRESearch(in.Query); err != nil {
		return nil, err
	} else if search != "" {
		q.Set("q", search)
	}

	var out model.RunbookListResponse
	if err := c.getJSON(ctx, "/runbooks?"+q.Encode(), model.MachineScopeOpsRead, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []model.Runbook{}
	}
	return out, nil
}

type getRunbookInput struct {
	RunbookID uint64 `json:"runbookId"`
}

type runbookDetailOutput struct {
	model.RunbookDetail
	ReviewPath string `json:"reviewPath"`
}

func (c *client) getRunbook(ctx context.Context, in getRunbookInput) (any, error) {
	if in.RunbookID == 0 {
		return nil, errors.New("runbookId must be a positive integer")
	}
	var out model.RunbookDetail
	if err := c.getJSON(ctx, fmt.Sprintf("/runbooks/%d", in.RunbookID), model.MachineScopeOpsRead, &out); err != nil {
		return nil, err
	}
	if out.Runbook.ID != in.RunbookID {
		return nil, errors.New("unexpected runbook detail response")
	}
	return runbookDetailOutput{
		RunbookDetail: out,
		ReviewPath:    fmt.Sprintf("/runbooks/%d", out.Runbook.ID),
	}, nil
}

type dryRunRunbookInput struct {
	RunbookID          uint64         `json:"runbookId"`
	Version            *uint32        `json:"version,omitempty"`
	ResourceID         *uint64        `json:"resourceId,omitempty"`
	ScopeEnvironmentID *uint64        `json:"scopeEnvironmentId,omitempty"`
	ScopeOwnerID       *uint64        `json:"scopeOwnerId,omitempty"`
	OwningTeamID       *uint64        `json:"owningTeamId,omitempty"`
	Params             map[string]any `json:"params,omitempty"`
}

type dryRunRunbookOutput struct {
	model.RunbookDryRunResponse
	ReviewPath string `json:"reviewPath"`
}

func (c *client) dryRunRunbook(ctx context.Context, in dryRunRunbookInput) (any, error) {
	if in.RunbookID == 0 {
		return nil, errors.New("runbookId must be a positive integer")
	}
	reqBody := model.RunbookDryRunRequest{
		Version:            in.Version,
		ResourceID:         in.ResourceID,
		ScopeEnvironmentID: in.ScopeEnvironmentID,
		ScopeOwnerID:       in.ScopeOwnerID,
		OwningTeamID:       in.OwningTeamID,
		Params:             in.Params,
	}
	var out model.RunbookDryRunResponse
	if err := c.doRequest(ctx, requestOptions{
		method:        http.MethodPost,
		path:          fmt.Sprintf("/runbooks/%d/dry-run", in.RunbookID),
		body:          reqBody,
		out:           &out,
		strict:        true,
		requiredScope: model.MachineScopeOpsRead,
	}); err != nil {
		return nil, err
	}
	if out.RunbookID != in.RunbookID {
		return nil, errors.New("unexpected runbook dry-run response")
	}
	return dryRunRunbookOutput{
		RunbookDryRunResponse: out,
		ReviewPath:            fmt.Sprintf("/runbooks/%d", in.RunbookID),
	}, nil
}

type getSREMetricsInput struct {
	Window        string `json:"window,omitempty"`
	TeamID        uint64 `json:"teamId,omitempty"`
	EnvironmentID uint64 `json:"environmentId,omitempty"`
	Tier          string `json:"tier,omitempty"`
}

func (c *client) getSREMetrics(ctx context.Context, in getSREMetricsInput) (any, error) {
	q := url.Values{}
	if win := strings.TrimSpace(in.Window); win != "" {
		w, _, err := model.ParseSREWindow(win)
		if err != nil {
			return nil, err
		}
		q.Set("window", w)
	}
	if in.TeamID > 0 {
		q.Set("teamId", strconv.FormatUint(in.TeamID, 10))
	}
	if in.EnvironmentID > 0 {
		q.Set("environmentId", strconv.FormatUint(in.EnvironmentID, 10))
	}
	if tier := strings.TrimSpace(in.Tier); tier != "" {
		norm := model.NormalizeEnvironmentTier(tier)
		if norm == "" {
			return nil, errors.New("tier must be one of production, staging, development, or test")
		}
		q.Set("tier", norm)
	}
	path := "/ops/metrics/sre"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var out model.SREMetricsResponse
	if err := c.getJSON(ctx, path, model.MachineScopeOpsRead, &out); err != nil {
		return nil, err
	}
	return out, nil
}

type listServiceSLOsInput struct {
	ResourceID    uint64 `json:"resourceId,omitempty"`
	EnvironmentID uint64 `json:"environmentId,omitempty"`
	SLIKind       string `json:"sliKind,omitempty"`
	IsActive      *bool  `json:"isActive,omitempty"`
	Page          int    `json:"page,omitempty"`
	PageSize      int    `json:"pageSize,omitempty"`
}

func (c *client) listServiceSLOs(ctx context.Context, in listServiceSLOsInput) (any, error) {
	page, pageSize, err := normalizeSREPage(in.Page, in.PageSize)
	if err != nil {
		return nil, err
	}
	q := url.Values{"page": {strconv.Itoa(page)}, "pageSize": {strconv.Itoa(pageSize)}}
	if in.ResourceID > 0 {
		q.Set("resourceId", strconv.FormatUint(in.ResourceID, 10))
	}
	if in.EnvironmentID > 0 {
		q.Set("environmentId", strconv.FormatUint(in.EnvironmentID, 10))
	}
	if kind := strings.TrimSpace(in.SLIKind); kind != "" {
		k, err := model.ValidateSLIKind(kind)
		if err != nil {
			return nil, err
		}
		q.Set("sliKind", k)
	}
	if in.IsActive != nil {
		q.Set("isActive", strconv.FormatBool(*in.IsActive))
	}
	var out model.ServiceSLOListResponse
	if err := c.getJSON(ctx, "/ops/slos?"+q.Encode(), model.MachineScopeOpsRead, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []model.ServiceSLOWithEvaluation{}
	}
	return out, nil
}

type listDiscoveryRunsInput struct {
	Source        string `json:"source,omitempty"`
	Status        string `json:"status,omitempty"`
	EnvironmentID uint64 `json:"environmentId,omitempty"`
	Page          int    `json:"page,omitempty"`
	PageSize      int    `json:"pageSize,omitempty"`
}

func (c *client) listDiscoveryRuns(ctx context.Context, in listDiscoveryRunsInput) (any, error) {
	page, pageSize, err := normalizeSREPage(in.Page, in.PageSize)
	if err != nil {
		return nil, err
	}
	q := url.Values{"page": {strconv.Itoa(page)}, "pageSize": {strconv.Itoa(pageSize)}}
	if src := strings.TrimSpace(in.Source); src != "" {
		v, err := model.ValidateDiscoveryRunSource(src)
		if err != nil {
			return nil, err
		}
		q.Set("source", v)
	}
	if st := strings.TrimSpace(in.Status); st != "" {
		v, err := model.ValidateDiscoveryRunStatus(st)
		if err != nil {
			return nil, err
		}
		q.Set("status", v)
	}
	if in.EnvironmentID > 0 {
		q.Set("environmentId", strconv.FormatUint(in.EnvironmentID, 10))
	}
	var out model.DiscoveryRunListResponse
	if err := c.getJSON(ctx, "/ops/discovery-runs?"+q.Encode(), model.MachineScopeOpsRead, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []model.DiscoveryRun{}
	}
	return out, nil
}

type postmortemDraftOutput struct {
	model.PostmortemDraft
	ReviewPath string `json:"reviewPath"`
}

func (c *client) getPostmortemDraft(ctx context.Context, in getIncidentInput) (any, error) {
	if in.IncidentID == 0 {
		return nil, errors.New("incidentId must be a positive integer")
	}
	var out model.PostmortemDraft
	if err := c.getJSON(ctx, fmt.Sprintf("/incidents/%d/postmortem-draft", in.IncidentID), model.MachineScopePostmortemDraft, &out); err != nil {
		return nil, err
	}
	if out.IncidentID != in.IncidentID {
		return nil, errors.New("unexpected postmortem draft response")
	}
	return postmortemDraftOutput{
		PostmortemDraft: out,
		ReviewPath:      fmt.Sprintf("/incidents/%d", in.IncidentID),
	}, nil
}

type savePostmortemDraftInput struct {
	IncidentID  uint64           `json:"incidentId"`
	Summary     *string          `json:"summary,omitempty"`
	RootCause   *string          `json:"rootCause,omitempty"`
	ActionItems *string          `json:"actionItems,omitempty"`
	Evidence    *json.RawMessage `json:"evidence,omitempty"`
}

func (c *client) savePostmortemDraft(ctx context.Context, in savePostmortemDraftInput) (any, error) {
	if in.IncidentID == 0 {
		return nil, errors.New("incidentId must be a positive integer")
	}
	req := model.PostmortemDraftUpsertRequest{
		Summary:     in.Summary,
		RootCause:   in.RootCause,
		ActionItems: in.ActionItems,
		Evidence:    in.Evidence,
	}
	if _, _, _, _, err := model.ValidatePostmortemDraftContent(req); err != nil {
		return nil, err
	}
	var out model.PostmortemDraft
	if err := c.doRequest(ctx, requestOptions{
		method:         http.MethodPut,
		path:           fmt.Sprintf("/incidents/%d/postmortem-draft", in.IncidentID),
		body:           req,
		out:            &out,
		strict:         true,
		requiredScope:  model.MachineScopePostmortemDraft,
		unconfirmedErr: errPostmortemDraftUnconfirmed,
	}); err != nil {
		return nil, err
	}
	if out.ID == 0 || out.IncidentID != in.IncidentID || out.Status != model.PostmortemDraftStatusDraft {
		return nil, errPostmortemDraftUnconfirmed
	}
	return postmortemDraftOutput{
		PostmortemDraft: out,
		ReviewPath:      fmt.Sprintf("/incidents/%d", in.IncidentID),
	}, nil
}
