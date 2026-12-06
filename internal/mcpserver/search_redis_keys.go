package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fan/controlhub/internal/model"
)

var redisSearchPrefixPattern = regexp.MustCompile(`^[A-Za-z0-9:_-]{1,128}$`)

type redisKeysInput struct {
	TargetID uint64 `json:"targetId" jsonschema:"Listed Redis target ID"`
	Prefix   string `json:"prefix" jsonschema:"Literal key prefix within an approved search prefix"`
}

type redisKeysOutput struct {
	Keys      []string `json:"keys"`
	Truncated *bool    `json:"truncated"`
}

func (c *client) searchRedisKeysCore(ctx context.Context, in redisKeysInput) (redisKeysOutput, error) {
	var empty redisKeysOutput
	if in.TargetID == 0 || !redisSearchPrefixPattern.MatchString(in.Prefix) {
		return empty, errors.New("choose a Redis target and a literal key prefix")
	}
	path := fmt.Sprintf("/query-targets/%d/redis/keys?%s", in.TargetID, url.Values{"pattern": {in.Prefix + "*"}}.Encode())
	var out redisKeysOutput
	if err := c.getJSON(ctx, path, model.MachineScopeGovernedSelect, &out); err != nil {
		return empty, err
	}
	if out.Keys == nil || out.Truncated == nil {
		return empty, errors.New("invalid Redis key search response")
	}
	return out, nil
}

func (c *client) searchRedisKeys(ctx context.Context, in redisKeysInput) (any, error) {
	return c.searchRedisKeysCore(ctx, in)
}

func (c *client) searchRedisKeysTyped(ctx context.Context, _ *mcp.CallToolRequest, in redisKeysInput) (*mcp.CallToolResult, redisKeysOutput, error) {
	out, err := c.searchRedisKeysCore(ctx, in)
	return nil, out, err
}
