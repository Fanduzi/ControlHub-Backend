package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
)

const (
	maxExplainStatementBytes = 16 << 10
	maxExplainIdentifierLen  = 128
)

type explainQueryInput struct {
	TargetID             uint64 `json:"targetId"`
	Statement            string `json:"statement"`
	Database             string `json:"database,omitempty"`
	Schema               string `json:"schema,omitempty"`
	ClickHouseGeneration string `json:"clickHouseGeneration,omitempty"`
	MaxRows              int    `json:"maxRows,omitempty"`
	Page                 int    `json:"page,omitempty"`
	PageSize             int    `json:"pageSize,omitempty"`
}

type explainQueryOutput struct {
	model.ExplainResponse
	ReviewPath string `json:"reviewPath"`
}

func (c *client) explainQuery(ctx context.Context, in explainQueryInput) (any, error) {
	if in.TargetID == 0 {
		return nil, errors.New("targetId must be a positive integer")
	}
	if strings.TrimSpace(in.Statement) == "" || len(in.Statement) > maxExplainStatementBytes || !utf8.ValidString(in.Statement) || strings.IndexByte(in.Statement, 0) >= 0 {
		return nil, errors.New("statement must be a non-empty UTF-8 SELECT within 16 KiB")
	}
	if len(in.Database) > maxExplainIdentifierLen || !utf8.ValidString(in.Database) || strings.IndexByte(in.Database, 0) >= 0 {
		return nil, errors.New("invalid database selector")
	}
	if len(in.Schema) > maxExplainIdentifierLen || !utf8.ValidString(in.Schema) || strings.IndexByte(in.Schema, 0) >= 0 {
		return nil, errors.New("invalid schema selector")
	}
	if in.Schema != "" && in.Database == "" {
		return nil, errors.New("schema requires a PostgreSQL database")
	}
	if in.ClickHouseGeneration != "" && !generationPattern.MatchString(in.ClickHouseGeneration) {
		return nil, errors.New("invalid ClickHouse generation")
	}
	if (in.Database != "" || in.Schema != "") && in.ClickHouseGeneration != "" {
		return nil, errors.New("database/schema and clickHouseGeneration cannot be combined")
	}
	if in.MaxRows < 0 || in.MaxRows > 500 {
		return nil, errors.New("maxRows must be between 1 and 500")
	}
	var pagination *model.QueryExecutePaginationRequest
	if in.Page != 0 || in.PageSize != 0 {
		if in.Database != "" || in.Schema != "" {
			return nil, errors.New("page and pageSize cannot be combined with database/schema")
		}
		if model.ValidatePagination(in.Page, in.PageSize) != nil {
			return nil, errors.New("specify a valid page and pageSize")
		}
		pagination = &model.QueryExecutePaginationRequest{Page: in.Page, PageSize: in.PageSize}
	}
	if c.containsToken(in.Statement, in.Database, in.Schema, in.ClickHouseGeneration) {
		return nil, errors.New("invalid explain request")
	}

	req := model.ExplainRequest{
		Statement:            in.Statement,
		Database:             in.Database,
		Schema:               in.Schema,
		ClickHouseGeneration: in.ClickHouseGeneration,
		MaxRows:              in.MaxRows,
		Pagination:           pagination,
	}

	var out model.ExplainResponse
	if err := c.doRequest(ctx, requestOptions{
		method:        http.MethodPost,
		path:          fmt.Sprintf("/query-targets/%d/explain", in.TargetID),
		body:          req,
		out:           &out,
		strict:        true,
		requiredScope: model.MachineScopeGovernedSelect,
	}); err != nil {
		return nil, err
	}
	if out.TargetResourceID != in.TargetID || out.Validate() != nil {
		return nil, errors.New("unexpected explain response")
	}
	if out.Nodes == nil {
		out.Nodes = []model.ExplainNode{}
	}
	if out.Risks == nil {
		out.Risks = []model.ExplainRisk{}
	}
	return explainQueryOutput{
		ExplainResponse: out,
		ReviewPath:      fmt.Sprintf("/query?targetId=%d", in.TargetID),
	}, nil
}
