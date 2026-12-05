package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fan/controlhub/internal/model"
)

const (
	maxExplainStatementBytes = 16 << 10
	maxExplainDatabaseBytes  = 128
)

type explainQueryInput struct {
	TargetID             uint64 `json:"targetId" jsonschema:"Resource ID returned by list_targets"`
	Statement            string `json:"statement" jsonschema:"One read-only SELECT statement to explain without executing (max 16 KiB)"`
	Database             string `json:"database,omitempty" jsonschema:"For PostgreSQL, select a database from list_targets"`
	ClickHouseGeneration string `json:"clickHouseGeneration,omitempty" jsonschema:"ClickHouse generation returned by list_targets"`
	MaxRows              int    `json:"maxRows,omitempty" jsonschema:"Optional ClickHouse row cap (1-500); omit for MySQL and PostgreSQL"`
}

type explainQueryOutput struct {
	model.ExplainResponse
	ReviewPath string `json:"reviewPath"`
}

func (u *Upstream) explainQuery(ctx context.Context, _ *mcp.CallToolRequest, in explainQueryInput) (*mcp.CallToolResult, explainQueryOutput, error) {
	var empty explainQueryOutput
	if in.TargetID == 0 {
		return nil, empty, errors.New("targetId must be a positive integer")
	}
	if strings.TrimSpace(in.Statement) == "" || len(in.Statement) > maxExplainStatementBytes || !utf8.ValidString(in.Statement) || strings.IndexByte(in.Statement, 0) >= 0 {
		return nil, empty, errors.New("statement must be a non-empty UTF-8 SELECT within 16 KiB")
	}
	if len(in.Database) > maxExplainDatabaseBytes || !utf8.ValidString(in.Database) || strings.IndexByte(in.Database, 0) >= 0 {
		return nil, empty, errors.New("invalid database selector")
	}
	if in.ClickHouseGeneration != "" && !generationPattern.MatchString(in.ClickHouseGeneration) {
		return nil, empty, errors.New("invalid ClickHouse generation")
	}
	if in.Database != "" && in.ClickHouseGeneration != "" {
		return nil, empty, errors.New("database and clickHouseGeneration cannot be combined")
	}
	if in.MaxRows < 0 || in.MaxRows > 500 {
		return nil, empty, errors.New("maxRows must be between 1 and 500")
	}
	if u.containsToken(in.Statement, in.Database, in.ClickHouseGeneration) {
		return nil, empty, errors.New("invalid explain request")
	}

	req := model.ExplainRequest{
		Statement:            in.Statement,
		Database:             in.Database,
		ClickHouseGeneration: in.ClickHouseGeneration,
		MaxRows:              in.MaxRows,
	}

	var out model.ExplainResponse
	if err := u.doRequest(ctx, requestOptions{
		method:        http.MethodPost,
		path:          fmt.Sprintf("/query-targets/%d/explain", in.TargetID),
		body:          req,
		out:           &out,
		strict:        true,
		requiredScope: model.MachineScopeGovernedSelect,
	}); err != nil {
		return nil, empty, err
	}
	if out.TargetResourceID != in.TargetID || out.Validate() != nil {
		return nil, empty, errors.New("unexpected explain response")
	}
	if out.Nodes == nil {
		out.Nodes = []model.ExplainNode{}
	}
	if out.Risks == nil {
		out.Risks = []model.ExplainRisk{}
	}
	return nil, explainQueryOutput{
		ExplainResponse: out,
		ReviewPath:      fmt.Sprintf("/query?targetId=%d", in.TargetID),
	}, nil
}
