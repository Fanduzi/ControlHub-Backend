package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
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

func (u *upstream) searchRedisKeys(ctx context.Context, _ *mcp.CallToolRequest, in redisKeysInput) (*mcp.CallToolResult, redisKeysOutput, error) {
	var empty redisKeysOutput
	if in.TargetID == 0 || !redisSearchPrefixPattern.MatchString(in.Prefix) || strings.Contains(in.Prefix, u.token) {
		return nil, empty, errors.New("choose a Redis target and a literal key prefix")
	}
	q := url.Values{"pattern": {in.Prefix + "*"}}
	path := fmt.Sprintf("/query-targets/%d/redis/keys?%s", in.TargetID, q.Encode())
	var out redisKeysOutput
	if err := u.request(ctx, http.MethodGet, path, nil, &out, true); err != nil {
		return nil, empty, err
	}
	if out.Keys == nil || out.Truncated == nil || len(out.Keys) > 50 {
		return nil, empty, errors.New("invalid Redis key search response")
	}
	for _, key := range out.Keys {
		if !strings.HasPrefix(key, in.Prefix) || !redisSearchPrefixPattern.MatchString(key) {
			return nil, empty, errors.New("invalid Redis key search response")
		}
	}
	return nil, out, nil
}
