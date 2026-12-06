// Package agentbridge implements the zero-trust loopback daemon core for the
// ControlHub BYOA (Bring Your Own Agent) local bridge.
package agentbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// ProtocolVersion is the wire contract identifier exposed by the local bridge.
	ProtocolVersion = "controlhub.agent-bridge/v1"
	// BridgeVersion is the semantic version reported by health and capabilities.
	BridgeVersion = "0.1.0"
	// ContextSchemaV1 is the required schema identifier for AgentContextEnvelopeV1.
	ContextSchemaV1 = "controlhub.agent-context/v1"

	DefaultListenAddr         = "127.0.0.1:4318"
	DefaultPairingTTL         = 10 * time.Minute
	DefaultMaxPairingFailures = 10
	DefaultSessionTTL         = 8 * time.Hour
	DefaultSessionIdleTTL     = 2 * time.Hour
	DefaultMaxSessionsPerAuth = 4
	DefaultEventBufferSize    = 512
	DefaultKeepaliveInterval  = 15 * time.Second
	DefaultApprovalTimeout    = 5 * time.Minute

	MaxPairBodyBytes    = 4 << 10  // 4 KiB
	MaxSessionBodyBytes = 64 << 10 // 64 KiB
)

// DefaultAllowedOrigins lists the default local Console origins permitted to
// talk to the loopback bridge.
var DefaultAllowedOrigins = []string{
	"http://localhost:3000",
	"http://localhost:3100",
}

// Action identifies one of the three scoped control-plane actions supported by
// the BYOA bridge.
type Action string

const (
	ActionQueryAssist        Action = "query_assist"
	ActionInvestigationDraft Action = "investigation_draft"
	ActionTopologyQA         Action = "topology_qa"
)

// ContextKind identifies one of the allowed AgentContextEnvelopeV1 kinds.
type ContextKind string

const (
	ContextKindQueryError           ContextKind = "query_error"
	ContextKindQueryExplain         ContextKind = "query_explain"
	ContextKindQueryExecution       ContextKind = "query_execution"
	ContextKindServiceInvestigation ContextKind = "service_investigation"
	ContextKindSavedInvestigation   ContextKind = "saved_investigation"
	ContextKindTopology             ContextKind = "topology"
)

// EventType enumerates normalized BridgeEvent types streamed over SSE.
type EventType string

const (
	EventSessionReady      EventType = "session.ready"
	EventTurnStarted       EventType = "turn.started"
	EventMessageDelta      EventType = "message.delta"
	EventReasoningDelta    EventType = "reasoning.delta"
	EventToolStarted       EventType = "tool.started"
	EventToolProgress      EventType = "tool.progress"
	EventToolCompleted     EventType = "tool.completed"
	EventApprovalRequested EventType = "approval.requested"
	EventApprovalResolved  EventType = "approval.resolved"
	EventTurnCompleted     EventType = "turn.completed"
	EventTurnFailed        EventType = "turn.failed"
	EventSessionClosed     EventType = "session.closed"
)

// ApprovalKind identifies the type of interactive approval requested by an agent.
type ApprovalKind string

const (
	ApprovalKindCommand    ApprovalKind = "command"
	ApprovalKindFileChange ApprovalKind = "file_change"
	ApprovalKindPermission ApprovalKind = "permission"
)

// ApprovalDecisionKind identifies an operator's or fail-closed policy's verdict.
type ApprovalDecisionKind string

const (
	ApprovalApprove ApprovalDecisionKind = "approve"
	ApprovalDecline ApprovalDecisionKind = "decline"
	ApprovalCancel  ApprovalDecisionKind = "cancel"
)

// ApprovalOption describes a selectable permission choice (used by ACP v1).
type ApprovalOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

// ApprovalRequest is issued by a Runtime adapter via SessionCallbacks.RequestApproval.
type ApprovalRequest struct {
	TurnID  string           `json:"turnId,omitempty"`
	Kind    ApprovalKind     `json:"kind"`
	Title   string           `json:"title"`
	Detail  string           `json:"detail,omitempty"`
	Command string           `json:"command,omitempty"`
	Cwd     string           `json:"cwd,omitempty"`
	Options []ApprovalOption `json:"options,omitempty"`
}

// ApprovalDecision is returned to the waiting Runtime adapter once resolved.
type ApprovalDecision struct {
	Decision ApprovalDecisionKind `json:"decision"`
	OptionID string               `json:"optionId,omitempty"`
}

// BridgeEvent is the normalized SSE event envelope emitted by the bridge.
type BridgeEvent struct {
	Seq          uint64          `json:"seq"`
	Timestamp    time.Time       `json:"timestamp"`
	SessionID    string          `json:"sessionId"`
	TurnID       string          `json:"turnId,omitempty"`
	Type         EventType       `json:"type"`
	Payload      json.RawMessage `json:"payload"`
	StreamSource string          `json:"-"`
}

// MCPConfig holds validated local controlhub-mcp launch parameters.
// PersonalToken stays strictly inside process memory and is never serialized.
type MCPConfig struct {
	Command               string   `json:"-"`
	BinarySHA256          string   `json:"-"`
	Args                  []string `json:"-"`
	URL                   string   `json:"-"`
	PersonalToken         string   `json:"-"`
	AllowedTools          []string `json:"-"`
	AllowInsecureLoopback bool     `json:"-"`
	SupportsLifecycleSock bool     `json:"-"`
}

// MCPToolsForAction returns the least-privilege controlhub-mcp tool allowlist
// bound to one BYOA action.
func MCPToolsForAction(action Action) []string {
	switch action {
	case ActionQueryAssist:
		return []string{"list_targets", "describe_table", "explain_query", "get_pg_lock_evidence"}
	case ActionInvestigationDraft:
		return []string{
			"list_resources", "get_resource_profile", "traverse_topology", "list_targets",
			"describe_table", "explain_query", "get_pg_lock_evidence", "get_service_investigation",
			"get_deployment_investigation", "list_investigations", "get_investigation", "save_investigation_draft",
		}
	case ActionTopologyQA:
		return []string{
			"list_resources", "get_resource_profile", "traverse_topology", "get_service_investigation",
			"get_deployment_investigation", "list_investigations", "get_investigation",
		}
	default:
		return nil
	}
}

// WithAllowedTools returns a copy scoped to the given tool allowlist,
// attaching --allowed-tools=<csv> to Args so even a binary swap fails closed.
func (c MCPConfig) WithAllowedTools(tools []string) MCPConfig {
	c.AllowedTools = append([]string(nil), tools...)
	c.Args = effectiveMCPArgs(c)
	return c
}

// effectiveMCPArgs returns a non-nil copy of cfg.Args with any prior
// --allowed-tools flag replaced by the authoritative --allowed-tools=<csv> flag
// whenever cfg.AllowedTools is non-empty.
func effectiveMCPArgs(cfg MCPConfig) []string {
	args := make([]string, 0, len(cfg.Args)+1)
	for i := 0; i < len(cfg.Args); i++ {
		a := cfg.Args[i]
		if a == "--allowed-tools" {
			// Skip separate flag value if present.
			if i+1 < len(cfg.Args) {
				i++
			}
			continue
		}
		if strings.HasPrefix(a, "--allowed-tools=") {
			continue
		}
		args = append(args, a)
	}
	if len(cfg.AllowedTools) > 0 {
		args = append(args, "--allowed-tools="+strings.Join(cfg.AllowedTools, ","))
	}
	return args
}

// Configured reports whether MCPConfig carries a complete, probed, and
// SHA-256-pinned MCP configuration.
func (c MCPConfig) Configured() bool {
	return c.Command != "" && c.BinarySHA256 != "" && c.URL != "" && c.PersonalToken != ""
}

// hasAnyMCPField reports whether any MCP launch parameter is partially populated
// so adapters fail closed instead of silently dropping an unpinned MCP config.
func (c MCPConfig) hasAnyMCPField() bool {
	return c.Command != "" || c.BinarySHA256 != "" || c.URL != "" || c.PersonalToken != ""
}

// String implements fmt.Stringer without ever revealing PersonalToken.
func (c MCPConfig) String() string {
	return fmt.Sprintf("MCPConfig{Command:%q, URL:%q, Configured:%t}", c.Command, c.URL, c.Configured())
}

// SessionStartRequest provides the validated session launch inputs to a Runtime.
type SessionStartRequest struct {
	SessionID             string
	WorkspaceDir          string
	Action                Action
	Context               json.RawMessage
	DeveloperInstructions string
	MCPConfig             MCPConfig
}

// TurnStartRequest provides the validated turn inputs to a SessionHandle.
type TurnStartRequest struct {
	TurnID  string
	Prompt  string
	Context json.RawMessage
}

// SessionCallbacks connects a Runtime adapter back into the bridge event hub
// and interactive approval state machine.
type SessionCallbacks interface {
	Emit(event BridgeEvent)
	RequestApproval(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error)
}

// CallbackFuncs adapts plain functions to SessionCallbacks (useful in tests).
type CallbackFuncs struct {
	EmitFunc            func(event BridgeEvent)
	RequestApprovalFunc func(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error)
}

// Emit invokes EmitFunc if set.
func (c CallbackFuncs) Emit(event BridgeEvent) {
	if c.EmitFunc != nil {
		c.EmitFunc(event)
	}
}

// RequestApproval invokes RequestApprovalFunc if set, failing closed otherwise.
func (c CallbackFuncs) RequestApproval(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
	if c.RequestApprovalFunc != nil {
		return c.RequestApprovalFunc(ctx, req)
	}
	return ApprovalDecision{Decision: ApprovalDecline}, errors.New("approval handler not configured")
}

// invokeApprovalCallback executes cb.RequestApproval on a child goroutine and
// returns promptly if ctx is canceled, preventing deadlocks when a direct
// approval callback calls SessionHandle.Close(ctx) synchronously while the
// adapter's stdioRPCClient onRequest goroutine is counted by reqWG.
func invokeApprovalCallback(ctx context.Context, cb SessionCallbacks, req ApprovalRequest) (ApprovalDecision, error) {
	if cb == nil {
		return ApprovalDecision{Decision: ApprovalDecline}, errors.New("approval handler not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ApprovalDecision{Decision: ApprovalCancel}, err
	}
	type approvalResult struct {
		dec ApprovalDecision
		err error
	}
	resCh := make(chan approvalResult, 1)
	go func() {
		dec, err := cb.RequestApproval(ctx, req)
		resCh <- approvalResult{dec: dec, err: err}
	}()
	select {
	case res := <-resCh:
		return res.dec, res.err
	case <-ctx.Done():
		return ApprovalDecision{Decision: ApprovalCancel}, ctx.Err()
	}
}

// SessionHandle represents a single live agent session managed by a Runtime.
type SessionHandle interface {
	StartTurn(ctx context.Context, req TurnStartRequest) (string, error)
	CancelTurn(ctx context.Context, turnID string) error
	Close(ctx context.Context) error
}

// Runtime represents an agent backend (e.g. Codex app-server or ACP v1 stdio)
// that can create isolated local agent sessions.
type Runtime interface {
	ID() string
	DisplayName() string
	Available() (bool, string)
	StartSession(ctx context.Context, req SessionStartRequest, callbacks SessionCallbacks) (SessionHandle, error)
}

// AdapterInfo describes a registered runtime in GET /v1/capabilities.
type AdapterInfo struct {
	ID                string `json:"id"`
	DisplayName       string `json:"displayName"`
	Available         bool   `json:"available"`
	UnavailableReason string `json:"unavailableReason,omitempty"`
}

// WorkspaceInfo exposes only an opaque workspace ID and basename label to the browser.
type WorkspaceInfo struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// BridgeCapabilities is returned by POST /v1/pair and GET /v1/capabilities.
type BridgeCapabilities struct {
	ProtocolVersion string          `json:"protocolVersion"`
	BridgeVersion   string          `json:"bridgeVersion"`
	MCPConfigured   bool            `json:"mcpConfigured"`
	Adapters        []AdapterInfo   `json:"adapters"`
	Workspaces      []WorkspaceInfo `json:"workspaces"`
}

// ErrorResponse is the wire JSON error envelope returned by the bridge.
type ErrorResponse struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

// Sentinel domain errors mapped to HTTP status codes by the router.
var (
	ErrUnauthorized        = errors.New("unauthorized")
	ErrPairingRateLimited  = errors.New("pairing locked due to too many failed attempts")
	ErrSessionNotFound     = errors.New("session not found")
	ErrSessionClosed       = errors.New("session closed")
	ErrSessionLimitReached = errors.New("maximum concurrent sessions reached")
	ErrTurnInProgress      = errors.New("a turn is already in progress for this session")
	ErrApprovalNotFound    = errors.New("approval not found or already resolved")
	ErrApprovalTimeout     = errors.New("approval timed out")
	ErrApprovalCanceled    = errors.New("approval canceled")
	ErrRateLimited         = errors.New("too many concurrent event subscribers for this session")
	errNoActiveTurn        = errors.New("no matching active turn")
	ErrAdapterUnavailable  = errors.New("requested adapter is unavailable")
	ErrReplayGap           = errors.New("requested afterSeq predates the retained event buffer")
	ErrBadRequest          = errors.New("bad request")
)
