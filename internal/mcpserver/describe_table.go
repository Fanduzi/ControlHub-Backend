package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fan/controlhub/internal/model"
)

type describeTableInput struct {
	TargetID uint64 `json:"targetId" jsonschema:"Resource ID returned by list_targets"`
	model.PersonalTableSchemaQuery
}

func (c *client) describeTableCore(ctx context.Context, in describeTableInput) (model.PersonalTableSchemaResponse, error) {
	var empty model.PersonalTableSchemaResponse
	if in.TargetID == 0 || in.Validate() != nil || c.containsToken(in.Table, in.Database) {
		return empty, errors.New("invalid table schema selector")
	}
	q := make(url.Values)
	if in.Database != "" {
		q.Set("database", in.Database)
	}
	if in.Table != "" {
		q.Set("table", in.Table)
	}
	if in.Page != 0 {
		q.Set("page", strconv.Itoa(in.Page))
	}
	path := fmt.Sprintf("/query-targets/%d/personal-table-schema", in.TargetID)
	if len(q) != 0 {
		path += "?" + q.Encode()
	}
	var out model.PersonalTableSchemaResponse
	if err := c.doRequest(ctx, requestOptions{
		method:        http.MethodGet,
		path:          path,
		out:           &out,
		strict:        true,
		requiredScope: model.MachineScopeGovernedSelect,
	}); err != nil {
		return empty, err
	}
	if !matchesTableSchema(in, out) {
		return empty, errors.New("unexpected table schema response")
	}
	return out, nil
}

func (c *client) describeTable(ctx context.Context, in describeTableInput) (any, error) {
	return c.describeTableCore(ctx, in)
}

func (c *client) describeTableTyped(ctx context.Context, _ *mcp.CallToolRequest, in describeTableInput) (*mcp.CallToolResult, model.PersonalTableSchemaResponse, error) {
	out, err := c.describeTableCore(ctx, in)
	return nil, out, err
}

func matchesTableSchema(in describeTableInput, out model.PersonalTableSchemaResponse) bool {
	if out.TargetID != in.TargetID || out.Database == "" || out.Tables == nil || len(out.Tables) > model.PersonalSchemaTablesPerPage {
		return false
	}
	switch out.Engine {
	case "postgresql":
		if in.Database == "" || out.Database != in.Database || out.Schema == "" {
			return false
		}
	case "mysql", "tidb":
		if in.Database != "" || out.Schema != "" {
			return false
		}
	default:
		return false
	}
	if in.Table != "" {
		if out.NextPage != nil || len(out.Tables) != 1 || out.Tables[0].Name != in.Table {
			return false
		}
		columns := out.Tables[0].Columns
		if len(columns) == 0 || len(columns) > model.PersonalSchemaColumnLimit || (out.Truncated && len(columns) != model.PersonalSchemaColumnLimit) {
			return false
		}
		for _, column := range columns {
			if column.Name == "" || column.DataType == "" {
				return false
			}
		}
		return true
	}
	if out.NextPage != nil && (*out.NextPage != max(in.Page, 1)+1 || *out.NextPage > model.PersonalSchemaMaxPage || !out.Truncated) {
		return false
	}
	for _, table := range out.Tables {
		if table.Name == "" || len(table.Columns) != 0 {
			return false
		}
	}
	return true
}
