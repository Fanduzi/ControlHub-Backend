package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func toolErrorResult(c *client, msg string) *mcp.CallToolResult {
	if c != nil && c.containsToken(msg) {
		msg = "unsafe upstream response"
	}
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: msg}},
	}
}

// addRawJSONTool registers a tool via Server.AddTool so arguments and results
// preserve exact uint64 > 2^53 lexemes (avoiding float64 remarshaling) and
// every outbound tool reply passes a final boundary token-leak check.
func addRawJSONTool[In any](
	s *mcp.Server,
	c *client,
	tool *mcp.Tool,
	fn func(context.Context, In) (any, error),
) {
	s.AddTool(tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var raw []byte
		if req != nil && req.Params != nil {
			raw = bytes.TrimSpace(req.Params.Arguments)
		}
		if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
			raw = []byte("{}")
		}
		if raw[0] != '{' {
			return toolErrorResult(c, "invalid tool arguments"), nil
		}
		var in In
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		dec.DisallowUnknownFields()
		if dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF {
			return toolErrorResult(c, "invalid tool arguments"), nil
		}
		out, err := fn(ctx, in)
		if err != nil {
			return toolErrorResult(c, err.Error()), nil
		}
		var data []byte
		switch v := out.(type) {
		case json.RawMessage:
			data = v
		case []byte:
			data = v
		default:
			data, err = json.Marshal(out)
			if err != nil {
				return toolErrorResult(c, "tool result unavailable"), nil
			}
		}
		if containsTokenInJSONBytes(data, c.token) {
			return toolErrorResult(c, "unsafe upstream response"), nil
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: string(data)}},
		}, nil
	})
}

func objectSchema(properties map[string]any, required ...string) map[string]any {
	schema := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func stringProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}
func enumStringProp(desc string, values ...string) map[string]any {
	return map[string]any{"type": "string", "enum": values, "description": desc}
}
func maxLenStringProp(desc string, maxLen int) map[string]any {
	return map[string]any{"type": "string", "maxLength": maxLen, "description": desc}
}
func boundedStringProp(desc string, minLen, maxLen int) map[string]any {
	return map[string]any{"type": "string", "minLength": minLen, "maxLength": maxLen, "description": desc}
}
func uint64Prop(desc string) map[string]any {
	return map[string]any{"type": "integer", "minimum": 0, "description": desc}
}
func positiveUint64Prop(desc string) map[string]any {
	return map[string]any{"type": "integer", "minimum": 1, "description": desc}
}
func intProp(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}
func boundedIntProp(desc string, minVal, maxVal int) map[string]any {
	return map[string]any{"type": "integer", "minimum": minVal, "maximum": maxVal, "description": desc}
}
func boolProp(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}
func openObjectProp(desc string) map[string]any {
	return map[string]any{"type": "object", "description": desc}
}
