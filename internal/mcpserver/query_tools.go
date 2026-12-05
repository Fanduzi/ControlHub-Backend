package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fan/controlhub/internal/model"
)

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

func (c *client) targets(ctx context.Context, page int, id uint64, search string) (model.PersonalTargetPage, error) {
	var out model.PersonalTargetPage
	if page < 1 || page > model.MaxPage {
		return out, errors.New("invalid page")
	}
	q := url.Values{"page": {strconv.Itoa(page)}, "pageSize": {"20"}}
	if search != "" {
		if len(search) > 128 || c.containsToken(search) {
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
	if err := c.doRequest(ctx, requestOptions{
		method:        http.MethodGet,
		path:          "/query-targets?" + q.Encode(),
		out:           &out,
		strict:        true,
		requiredScope: model.MachineScopeGovernedSelect,
	}); err != nil {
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
			if name.Name == "" || name.Kind == "" || c.containsToken(name.Name, name.Parent) {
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

func (c *client) listTargetsTyped(ctx context.Context, _ *mcp.CallToolRequest, in listInput) (*mcp.CallToolResult, model.PersonalTargetPage, error) {
	if in.Page == 0 {
		in.Page = 1
	}
	out, err := c.targets(ctx, in.Page, 0, strings.TrimSpace(in.Search))
	return nil, out, err
}

func (c *client) listTargets(ctx context.Context, in listInput) (any, error) {
	if in.Page == 0 {
		in.Page = 1
	}
	return c.targets(ctx, in.Page, 0, strings.TrimSpace(in.Search))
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

func (c *client) runQuery(ctx context.Context, in queryInput) (any, error) {
	if in.MaxRows == 0 {
		in.MaxRows = 20
	}
	if in.TargetID == 0 || in.MaxRows < 1 || in.MaxRows > 500 {
		return nil, errors.New("choose a listed target and a row cap between 1 and 500")
	}
	req := model.QueryExecuteRequest{Statement: in.Statement, MaxRows: in.MaxRows, Capabilities: []string{"cellTruncated"}}
	if req.ValidateShape() != nil || c.containsToken(in.Statement, in.MongoSnapshot, in.Database, in.ClickHouseGeneration) {
		return nil, errors.New("invalid query request")
	}
	page, err := c.targets(ctx, 1, in.TargetID, "")
	if err != nil {
		return nil, err
	}
	if len(page.Items) != 1 || page.Items[0].ResourceID != in.TargetID {
		return nil, errors.New("target unavailable")
	}
	target := page.Items[0]
	if err := bindToolQuery(&req, in, target); err != nil {
		return nil, err
	}
	var res wireResult
	strict := c.strictSQL || target.Engine == "redis" || target.Engine == "mongodb" || target.Engine == "clickhouse"
	if err := c.doRequest(ctx, requestOptions{
		method:         http.MethodPost,
		path:           fmt.Sprintf("/query-targets/%d/execute", in.TargetID),
		body:           req,
		out:            &res,
		strict:         strict,
		requiredScope:  model.MachineScopeGovernedSelect,
		unconfirmedErr: errOutcomeUnconfirmed,
	}); err != nil {
		return nil, err
	}
	if res.Target != in.TargetID || res.Engine != target.Engine || res.ExecutionID == 0 || res.Status != "success" || res.Count == nil || *res.Count != len(res.Rows) || res.Rows == nil || res.Truncated == nil || len(res.Rows) > req.MaxRows || len(res.Columns) == 0 || len(res.Flags) != len(res.Rows) {
		if c.legacyCompat {
			return nil, errors.New("query result unavailable")
		}
		return nil, errOutcomeUnconfirmed
	}
	if target.Engine == "postgresql" && (res.Context == nil || res.Context.Database != req.Database || res.Context.Schema != req.Schema) {
		if c.legacyCompat {
			return nil, errors.New("query connection mismatch")
		}
		return nil, errOutcomeUnconfirmed
	}
	if (target.Engine == "redis" && (len(res.Rows) != 1 || len(res.Columns) != 1 || *res.Truncated)) || !validToolPage(req, target.Engine, res) {
		if c.legacyCompat {
			return nil, errors.New("incomplete query result")
		}
		return nil, errOutcomeUnconfirmed
	}
	pagination := res.Pagination
	names := make([]string, 0, len(res.Columns))
	for _, col := range res.Columns {
		if col.Name == "" || !col.CopyAllowed || col.DisplayMode != model.ResultDisclosureRawCopyAllowed {
			return nil, errors.New("query_result_disclosure_blocked")
		}
		names = append(names, col.Name)
	}
	for i, row := range res.Rows {
		if len(row) != len(names) || len(res.Flags[i]) != len(names) {
			if c.legacyCompat {
				return nil, errors.New("incomplete query result")
			}
			return nil, errOutcomeUnconfirmed
		}
		for j, cell := range row {
			if res.Flags[i][j] == nil || *res.Flags[i][j] || len(cell) == 0 || cell[0] == '{' || cell[0] == '[' {
				return nil, errors.New("query_result_disclosure_blocked")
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
		if c.legacyCompat {
			return nil, errors.New("query result unavailable")
		}
		return nil, errOutcomeUnconfirmed
	}
	if containsTokenInJSONBytes(data, c.token) {
		return nil, errors.New("unsafe upstream response")
	}
	return json.RawMessage(data), nil
}

func (c *client) runQueryTyped(ctx context.Context, _ *mcp.CallToolRequest, in queryInput) (*mcp.CallToolResult, any, error) {
	raw, err := c.runQuery(ctx, in)
	if err != nil {
		return nil, nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(raw.(json.RawMessage))}}}, nil, nil
}
