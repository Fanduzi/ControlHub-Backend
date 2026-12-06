package mcpserver

import (
	"context"
	"errors"
	"fmt"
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
	if in.TargetID == 0 || in.Validate() != nil {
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
	if err := c.getJSON(ctx, path, model.MachineScopeGovernedSelect, &out); err != nil {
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
	if out.TargetID != in.TargetID || out.Database == "" || out.Tables == nil {
		return false
	}
	if out.Engine == "postgresql" && (in.Database == "" || out.Database != in.Database || out.Schema == "") {
		return false
	}
	if in.Table != "" && (len(out.Tables) != 1 || out.Tables[0].Name != in.Table) {
		return false
	}
	return true
}
