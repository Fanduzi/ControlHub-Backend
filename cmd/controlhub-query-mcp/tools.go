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
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const maxResponseBytes = 1 << 20

type listInput struct {
	Search string `json:"search,omitempty" jsonschema:"Optional target display name filter"`
	Page   int    `json:"page,omitempty" jsonschema:"One-based page number; defaults to 1"`
}
type queryInput struct {
	TargetID             uint64 `json:"targetId" jsonschema:"Resource ID returned by list_targets"`
	Statement            string `json:"statement" jsonschema:"One governed read in the target engine's query language"`
	Database             string `json:"database,omitempty" jsonschema:"For PostgreSQL, select a database from list_targets"`
	MaxRows              int    `json:"maxRows,omitempty" jsonschema:"Overall row cap, default 20, maximum 500; upstream limits still apply"`
	Page                 int    `json:"page,omitempty" jsonschema:"MongoDB or ClickHouse page, starting at 1; specify pageSize"`
	PageSize             int    `json:"pageSize,omitempty" jsonschema:"MongoDB or ClickHouse rows per page"`
	MongoSnapshot        string `json:"mongoSnapshot,omitempty" jsonschema:"MongoDB snapshot from the preceding page of the same query"`
	ClickHouseGeneration string `json:"clickHouseGeneration,omitempty" jsonschema:"ClickHouse generation returned by list_targets"`
}

// errOutcomeUnconfirmed marks an Execute whose fate the gateway never stated.
// The request may have run, so the client must not read the failure as a
// refusal and must not retry blindly.
var errOutcomeUnconfirmed = errors.New("query outcome unconfirmed; no retry was submitted")

// Only bounded error identifiers are displayed to clients.
var controlledCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{2,63}$`)

var generationPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

func controlledHTTPError(status int, reader io.Reader) error {
	var e struct {
		Code string `json:"error"`
	}
	if json.NewDecoder(io.LimitReader(reader, 4096)).Decode(&e) == nil && controlledCodePattern.MatchString(e.Code) {
		return errors.New(e.Code)
	}
	return fmt.Errorf("ControlHub request refused (HTTP %d)", status)
}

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
		// A backend error can follow SQL execution and a rolled-back audit write.
		if method == http.MethodPost && resp.StatusCode >= 500 {
			return errOutcomeUnconfirmed
		}
		return controlledHTTPError(resp.StatusCode, resp.Body)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil && method == http.MethodPost {
		return errOutcomeUnconfirmed
	}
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
		if !validPersonalTarget(item) {
			return model.PersonalTargetPage{}, errors.New("invalid personal target")
		}
		for _, name := range item.SchemaPreview {
			if name.Name == "" || name.Kind == "" || strings.Contains(name.Name, u.token) || strings.Contains(name.Parent, u.token) {
				return model.PersonalTargetPage{}, errors.New("invalid personal schema preview")
			}
		}
		if item.ClickHouseGeneration != "" && !generationPattern.MatchString(item.ClickHouseGeneration) {
			return model.PersonalTargetPage{}, errors.New("invalid generation")
		}
	}
	return out, nil
}

// validPersonalTarget checks the per-engine fields before forwarding discovery.
func validPersonalTarget(target model.PersonalQueryTarget) bool {
	if target.ResourceID == 0 || strings.TrimSpace(target.DisplayName) == "" {
		return false
	}
	if (target.ClickHouseGeneration != "") != (target.Engine == "clickhouse") || (target.MongoPaging && target.Engine != "mongodb") || (len(target.RedisSearchPrefixes) != 0 && target.Engine != "redis") {
		return false
	}
	if target.Engine != "postgresql" && len(target.Connections) != 0 {
		return false
	}
	switch target.Engine {
	case "mysql", "tidb", "postgresql":
		return len(target.SchemaPreview) == 0
	case "redis":
		return len(target.SchemaPreview) > 0 || len(target.RedisSearchPrefixes) > 0
	case "mongodb", "clickhouse":
		return len(target.SchemaPreview) > 0
	}
	return false
}

func (u *upstream) listTargets(ctx context.Context, _ *mcp.CallToolRequest, in listInput) (*mcp.CallToolResult, model.PersonalTargetPage, error) {
	if in.Page == 0 {
		in.Page = 1
	}
	out, err := u.targets(ctx, in.Page, 0, strings.TrimSpace(in.Search))
	return nil, out, err
}

type wirePagination struct {
	Page            int   `json:"page"`
	PageSize        int   `json:"pageSize"`
	HasPreviousPage *bool `json:"hasPreviousPage"`
	HasNextPage     *bool `json:"hasNextPage"`
}

type sqlHandoff struct {
	Filename  string `json:"filename"`
	Statement string `json:"statement"`
	Database  string `json:"database,omitempty"`
	Schema    string `json:"schema,omitempty"`
}

type queryPage struct {
	TargetID      uint64              `json:"targetId"`
	Engine        string              `json:"engine"`
	ReviewPath    string              `json:"reviewPath"`
	SQLHandoff    *sqlHandoff         `json:"sqlHandoff,omitempty"`
	ExecutionID   uint64              `json:"executionId"`
	Columns       []string            `json:"columns"`
	Rows          [][]json.RawMessage `json:"rows"`
	Truncated     bool                `json:"truncated"`
	Pagination    *wirePagination     `json:"pagination,omitempty"`
	MongoSnapshot string              `json:"mongoSnapshot,omitempty"`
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
	DurationMS    int64           `json:"durationMs"`
	LimitApplied  int             `json:"limitApplied"`
	ExecutedAt    time.Time       `json:"executedAt"`
	Pagination    *wirePagination `json:"pagination"`
	MongoSnapshot string          `json:"mongoSnapshot"`
}

func (u *upstream) runQuery(ctx context.Context, _ *mcp.CallToolRequest, in queryInput) (*mcp.CallToolResult, any, error) {
	if in.MaxRows == 0 {
		in.MaxRows = 20
	}
	if in.TargetID == 0 || in.MaxRows < 1 || in.MaxRows > 500 {
		return nil, nil, errors.New("choose a listed target and a row cap between 1 and 500")
	}
	req := model.QueryExecuteRequest{Statement: in.Statement, MaxRows: in.MaxRows, Capabilities: []string{"cellTruncated"}}
	if req.ValidateShape() != nil || strings.Contains(in.Statement, u.token) || strings.Contains(in.MongoSnapshot, u.token) || strings.Contains(in.Database, u.token) || strings.Contains(in.ClickHouseGeneration, u.token) {
		return nil, nil, errors.New("invalid query request")
	}
	page, err := u.targets(ctx, 1, in.TargetID, "")
	if err != nil {
		return nil, nil, err
	}
	if len(page.Items) != 1 || page.Items[0].ResourceID != in.TargetID {
		return nil, nil, errors.New("target unavailable")
	}
	target := page.Items[0]
	if err := bindToolQuery(&req, in, target); err != nil {
		return nil, nil, err
	}
	var res wireResult
	strict := target.Engine == "redis" || target.Engine == "mongodb" || target.Engine == "clickhouse"
	if err := u.request(ctx, http.MethodPost, fmt.Sprintf("/query-targets/%d/execute", in.TargetID), req, &res, strict); err != nil {
		return nil, nil, err
	}
	if res.Target != in.TargetID || res.Engine != target.Engine || res.ExecutionID == 0 || res.Status != "success" || res.Count == nil || *res.Count != len(res.Rows) || res.Rows == nil || res.Truncated == nil || len(res.Rows) > req.MaxRows || len(res.Columns) == 0 || len(res.Flags) != len(res.Rows) {
		return nil, nil, errors.New("query result unavailable")
	}
	if target.Engine == "postgresql" && (res.Context == nil || res.Context.Database != req.Database || res.Context.Schema != req.Schema) {
		return nil, nil, errors.New("query connection mismatch")
	}
	if (target.Engine == "redis" && (len(res.Rows) != 1 || len(res.Columns) != 1 || *res.Truncated)) || !validToolPage(req, target.Engine, res) {
		return nil, nil, errors.New("incomplete query result")
	}
	pagination := res.Pagination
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
	truncated := *res.Truncated || (pagination != nil && *pagination.HasNextPage)
	// Keep JSON number lexemes intact, including UInt64 values larger than 2^53.
	out := queryPage{
		TargetID: target.ResourceID, Engine: target.Engine, ExecutionID: res.ExecutionID,
		ReviewPath: fmt.Sprintf("/query?targetId=%d&aiExecutionId=%d", target.ResourceID, res.ExecutionID),
		Columns:    names, Rows: res.Rows, Truncated: truncated, Pagination: pagination, MongoSnapshot: res.MongoSnapshot,
	}
	switch target.Engine {
	case "mysql", "tidb", "postgresql", "clickhouse":
		out.SQLHandoff = &sqlHandoff{Filename: fmt.Sprintf("query-%d.sql", res.ExecutionID), Statement: req.Statement, Database: req.Database, Schema: req.Schema}
	}
	data, err := json.Marshal(out)
	if err != nil {
		return nil, nil, errors.New("query result unavailable")
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(data)}}}, nil, nil
}
