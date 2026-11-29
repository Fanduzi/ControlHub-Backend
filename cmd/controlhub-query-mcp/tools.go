package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/fan/controlhub/internal/model"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const maxResponseBytes = 1 << 20

type listInput struct {
	Search string `json:"search,omitempty" jsonschema:"Optional target display name filter"`
	Page   int    `json:"page,omitempty" jsonschema:"One-based page number; defaults to 1"`
}
type queryInput struct {
	TargetID  uint64 `json:"targetId" jsonschema:"Resource ID returned by list_targets"`
	Statement string `json:"statement" jsonschema:"One read-only SQL statement"`
	Database  string `json:"database,omitempty" jsonschema:"For PostgreSQL, select a database from list_targets"`
	MaxRows   int    `json:"maxRows,omitempty" jsonschema:"Overall row cap, default 20, maximum 500; upstream limits still apply"`
}

// errOutcomeUnconfirmed marks an Execute whose fate the gateway never stated.
// The request may have run, so the client must not read the failure as a
// refusal and must not retry blindly.
var errOutcomeUnconfirmed = errors.New("query outcome unconfirmed; no retry was submitted")

// controlledCode is a documented ControlHub error code, which means the
// server stated a definite outcome and the code is safe to surface verbatim.
type controlledCode string

func (c controlledCode) Error() string { return string(c) }

// controlledCodePattern matches the fixed error vocabulary this server
// publishes: a lowercase snake_case token. Enumerating the codes by hand kept
// drifting from what the API actually emits (page_out_of_range,
// pg_version_unsupported, the connection sentinels), so the shape is validated
// instead of the values — a well-formed code is one the server stated, and it
// carries no free text the client could reflect.
var controlledCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{2,63}$`)

func controlledHTTPError(status int, reader io.Reader) error {
	var e struct {
		Code string `json:"error"`
	}
	if json.NewDecoder(io.LimitReader(reader, 4096)).Decode(&e) == nil && controlledCodePattern.MatchString(e.Code) {
		return controlledCode(e.Code)
	}
	return fmt.Errorf("ControlHub request refused (HTTP %d)", status)
}

// isRecordedOutcome reports whether err is a code that names a terminal outcome
// ControlHub recorded, which is the only kind of 5xx that settles an Execute's
// fate for the client. A gateway or intermediary code is not evidence that the
// server ever saw the request.
func isRecordedOutcome(err error) bool {
	var code controlledCode
	return errors.As(err, &code) && code == recordedOutcomeCode
}

const recordedOutcomeCode controlledCode = "query_backend_error"

func (u *upstream) request(ctx context.Context, method, path string, body any, out any, strict bool) error {
	var r io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return errors.New("invalid query request")
		}
		r = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.origin+path, r)
	if err != nil {
		return errors.New("invalid ControlHub request")
	}
	req.GetBody = nil
	req.Header.Set("Authorization", "Bearer "+u.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := u.http.Do(req)
	if err != nil {
		if method == http.MethodPost {
			return errOutcomeUnconfirmed
		}
		return errors.New("ControlHub discovery unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		err := controlledHTTPError(resp.StatusCode, resp.Body)
		// A 4xx is a refusal the server itself stated, so it stays a refusal
		// even under a code this client does not document yet. On a 5xx only a
		// code that names a recorded terminal outcome proves the Execute's fate:
		// any other 5xx body — including a shaped gateway code such as
		// gateway_timeout — may have been produced after ControlHub accepted the
		// Execute, so its outcome stays unknown.
		if method == http.MethodPost && resp.StatusCode >= 500 && !isRecordedOutcome(err) {
			return errOutcomeUnconfirmed
		}
		return err
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(data) > maxResponseBytes {
		return errors.New("incomplete or oversized ControlHub response")
	}
	if bytes.Contains(data, []byte(u.token)) {
		return errors.New("unsafe upstream response")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if strict {
		dec.DisallowUnknownFields()
	}
	if dec.Decode(out) != nil || dec.Decode(new(any)) != io.EOF {
		return errors.New("unexpected ControlHub response contract")
	}
	return nil
}

func (u *upstream) targets(ctx context.Context, page int, id uint64, search string) (model.PersonalTargetPage, error) {
	var out model.PersonalTargetPage
	if page < 1 || page > model.MaxPage {
		return out, errors.New("invalid page")
	}
	q := url.Values{"page": {strconv.Itoa(page)}, "pageSize": {"20"}}
	if search != "" {
		if len(search) > 128 || strings.Contains(search, u.token) {
			return out, errors.New("invalid target search")
		}
		q.Set("q", search)
	}
	if id != 0 {
		q.Set("targetId", strconv.FormatUint(id, 10))
		q.Set("pageSize", "1")
	}
	// The personal projection is distinctive. A human or service-principal
	// response is rejected before its data can leave this process.
	if err := u.request(ctx, http.MethodGet, "/query-targets?"+q.Encode(), nil, &out, true); err != nil {
		return model.PersonalTargetPage{}, err
	}
	if out.Items == nil || len(out.Items) > 20 || (out.NextPage != nil && *out.NextPage != page+1) {
		return model.PersonalTargetPage{}, errors.New("invalid personal target page")
	}
	for _, item := range out.Items {
		if item.ResourceID == 0 || strings.TrimSpace(item.DisplayName) == "" || (item.Engine != "mysql" && item.Engine != "tidb" && item.Engine != "postgresql") {
			return model.PersonalTargetPage{}, errors.New("invalid personal target")
		}
	}
	return out, nil
}

func (u *upstream) listTargets(ctx context.Context, _ *mcp.CallToolRequest, in listInput) (*mcp.CallToolResult, model.PersonalTargetPage, error) {
	if in.Page == 0 {
		in.Page = 1
	}
	out, err := u.targets(ctx, in.Page, 0, strings.TrimSpace(in.Search))
	return nil, out, err
}

type queryPage struct {
	ExecutionID uint64                                `json:"executionId"`
	Columns     []string                              `json:"columns"`
	Rows        [][]json.RawMessage                   `json:"rows"`
	Truncated   bool                                  `json:"truncated"`
	Pagination  *model.QueryExecutePaginationResponse `json:"pagination,omitempty"`
}

type wireResult struct {
	Target      uint64                    `json:"targetResourceId"`
	ExecutionID uint64                    `json:"executionId"`
	Status      string                    `json:"status"`
	Engine      string                    `json:"engine"`
	Columns     []model.QueryResultColumn `json:"columns"`
	Rows        [][]json.RawMessage       `json:"rows"`
	Count       *int                      `json:"rowCount"`
	Truncated   *bool                     `json:"truncated"`
	Flags       [][]*bool                 `json:"cellTruncated"`
	Context     *struct {
		Database string `json:"database"`
		Schema   string `json:"schema"`
	} `json:"context"`
	Pagination *model.QueryExecutePaginationResponse `json:"pagination"`
}

func (u *upstream) runQuery(ctx context.Context, _ *mcp.CallToolRequest, in queryInput) (*mcp.CallToolResult, any, error) {
	if in.MaxRows == 0 {
		in.MaxRows = 20
	}
	if in.TargetID == 0 || in.MaxRows < 1 || in.MaxRows > 500 {
		return nil, nil, errors.New("choose a listed target and a row cap between 1 and 500")
	}
	req := model.QueryExecuteRequest{Statement: in.Statement, MaxRows: in.MaxRows, Capabilities: []string{"cellTruncated"}}
	if req.ValidateShape() != nil || strings.Contains(in.Statement, u.token) {
		return nil, nil, errors.New("invalid SQL request")
	}
	page, err := u.targets(ctx, 1, in.TargetID, "")
	if err != nil {
		return nil, nil, err
	}
	if len(page.Items) != 1 || page.Items[0].ResourceID != in.TargetID {
		return nil, nil, errors.New("target unavailable")
	}
	target := page.Items[0]
	if target.Engine == "postgresql" {
		for _, c := range target.Connections {
			if in.Database != "" && c.Database == in.Database && c.DefaultSchema != "" {
				req.Database, req.Schema = c.Database, c.DefaultSchema
				break
			}
		}
		if req.Database == "" {
			return nil, nil, errors.New("select an available PostgreSQL database")
		}
	} else if in.Database != "" {
		return nil, nil, errors.New("database selection is for PostgreSQL only")
	}
	// Each invocation is one attempt. Never retry a POST after an uncertain outcome.
	key, err := uuid.NewRandom()
	if err != nil {
		return nil, nil, errors.New("could not identify the query attempt")
	}
	req.ClientExecutionID = key.String()
	var res wireResult
	if err := u.request(ctx, http.MethodPost, fmt.Sprintf("/query-targets/%d/execute", in.TargetID), req, &res, false); err != nil {
		return nil, nil, err
	}
	if res.Target != in.TargetID || res.Engine != target.Engine || res.ExecutionID == 0 || res.Status != "success" || res.Count == nil || *res.Count != len(res.Rows) || res.Rows == nil || res.Truncated == nil || len(res.Rows) > in.MaxRows || len(res.Columns) == 0 || len(res.Flags) != len(res.Rows) {
		return nil, nil, errors.New("query result unavailable")
	}
	if target.Engine == "postgresql" && (res.Context == nil || res.Context.Database != req.Database || res.Context.Schema != req.Schema) {
		return nil, nil, errors.New("query connection mismatch")
	}
	// A PostgreSQL page always carries its page metadata; without it the client
	// cannot tell whether more rows exist, so an envelope that omits it fails
	// closed instead of reading as complete.
	if target.Engine == "postgresql" && res.Pagination == nil {
		return nil, nil, errors.New("incomplete query result")
	}
	names := make([]string, 0, len(res.Columns))
	for _, c := range res.Columns {
		if c.Name == "" || !c.CopyAllowed || c.DisplayMode != model.ResultDisclosureRawCopyAllowed {
			return nil, nil, errors.New("query_result_disclosure_blocked")
		}
		names = append(names, c.Name)
	}
	for i, row := range res.Rows {
		if len(row) != len(names) || len(res.Flags[i]) != len(names) {
			return nil, nil, errors.New("incomplete query result")
		}
		for j, cell := range row {
			if res.Flags[i][j] == nil || *res.Flags[i][j] || len(cell) == 0 || cell[0] == '{' || cell[0] == '[' {
				return nil, nil, errors.New("query_result_disclosure_blocked")
			}
		}
	}
	// A page with another page behind it is not the whole answer even when the
	// row budget did not truncate it, so truncated never understates.
	truncated := *res.Truncated
	pagination := res.Pagination
	if pagination != nil {
		copy := *pagination
		pagination = &copy
		if pagination.HasNextPage {
			truncated = true
		}
	}
	// Keep JSON number lexemes intact, including UInt64 values larger than 2^53.
	data, err := json.Marshal(queryPage{res.ExecutionID, names, res.Rows, truncated, pagination})
	if err != nil {
		return nil, nil, errors.New("query result unavailable")
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(data)}}}, nil, nil
}
