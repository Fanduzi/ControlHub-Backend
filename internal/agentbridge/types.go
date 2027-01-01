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

	"github.com/fan/controlhub/internal/version"
)

const (
	ProtocolVersion        = "controlhub.agent-bridge/v1"
	ContextSchemaV1        = "controlhub.agent-context/v1"
	ControlHubMCPToolCount = 42

	DefaultListenAddr         = "127.0.0.1:4318"
	DefaultPairingTTL         = 10 * time.Minute
	DefaultMaxPairingFailures = 10
	DefaultSessionTTL         = 8 * time.Hour
	DefaultSessionIdleTTL     = 2 * time.Hour
	DefaultPersistentIdleTTL  = 30 * 24 * time.Hour
	DefaultMaxSessionsPerAuth = 4
	DefaultEventBufferSize    = 512
	DefaultKeepaliveInterval  = 15 * time.Second
	DefaultApprovalTimeout    = 5 * time.Minute

	MaxPairBodyBytes    = 4 << 10  // 4 KiB
	MaxSessionBodyBytes = 64 << 10 // 64 KiB
)

var BridgeVersion = version.Tag()

var DefaultAllowedOrigins = []string{
	"http://localhost:3000",
	"http://localhost:3100",
}

type Action string

const (
	ActionQueryAssist        Action = "query_assist"
	ActionInvestigationDraft Action = "investigation_draft"
	ActionTopologyQA         Action = "topology_qa"
	ActionIncidentTriage     Action = "incident_triage"
	ActionConsoleAssistant   Action = "console_assistant"
)

type ContextKind string

const (
	ContextKindQueryError           ContextKind = "query_error"
	ContextKindQueryExplain         ContextKind = "query_explain"
	ContextKindQueryExecution       ContextKind = "query_execution"
	ContextKindServiceInvestigation ContextKind = "service_investigation"
	ContextKindSavedInvestigation   ContextKind = "saved_investigation"
	ContextKindTopology             ContextKind = "topology"
	ContextKindIncident             ContextKind = "incident"
	ContextKindPageAssistant        ContextKind = "page_assistant"
)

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

type ApprovalKind string

const (
	ApprovalKindCommand    ApprovalKind = "command"
	ApprovalKindFileChange ApprovalKind = "file_change"
	ApprovalKindPermission ApprovalKind = "permission"
)

type ApprovalDecisionKind string

const (
	ApprovalApprove ApprovalDecisionKind = "approve"
	ApprovalDecline ApprovalDecisionKind = "decline"
	ApprovalCancel  ApprovalDecisionKind = "cancel"
)

type ApprovalOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

type ApprovalRequest struct {
	TurnID  string           `json:"turnId,omitempty"`
	Kind    ApprovalKind     `json:"kind"`
	Title   string           `json:"title"`
	Detail  string           `json:"detail,omitempty"`
	Command string           `json:"command,omitempty"`
	Cwd     string           `json:"cwd,omitempty"`
	Options []ApprovalOption `json:"options,omitempty"`
}

type ApprovalDecision struct {
	Decision ApprovalDecisionKind `json:"decision"`
	OptionID string               `json:"optionId,omitempty"`
}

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
// PersonalToken is omitted from JSON serialization and HTTP/SSE responses; when
// persistent MCP configuration is enabled, SaveMCPEnvFile writes it only to the
// local owner-only (0600) mcp.env file.
type MCPConfig struct {
	Command               string   `json:"-"`
	Args                  []string `json:"-"`
	URL                   string   `json:"-"`
	PersonalToken         string   `json:"-"`
	AllowedTools          []string `json:"-"`
	AllowInsecureLoopback bool     `json:"-"`
}

// MCPToolsForAction returns the least-privilege controlhub-mcp tool allowlist for action.
func MCPToolsForAction(action Action) []string {
	switch action {
	case ActionQueryAssist:
		return []string{"list_targets", "describe_table", "explain_query", "get_pg_lock_evidence"}
	case ActionInvestigationDraft:
		return []string{
			"list_resources", "get_resource_profile", "traverse_topology", "list_targets",
			"describe_table", "explain_query", "get_pg_lock_evidence", "get_service_investigation",
			"get_deployment_investigation", "get_db_workload_attribution", "get_db_health_profile",
			"get_db_maintenance_status", "get_table_lifecycle_timeline", "list_investigations", "get_investigation", "save_investigation_draft",
		}
	case ActionTopologyQA:
		return []string{
			"list_resources", "get_resource_profile", "traverse_topology", "get_blast_radius",
			"get_service_investigation", "get_deployment_investigation", "list_investigations", "get_investigation",
		}
	case ActionIncidentTriage:
		return []string{
			"list_resources", "get_resource_profile", "traverse_topology", "get_blast_radius",
			"list_incidents", "get_incident", "get_incident_forensics", "get_db_workload_attribution",
			"get_db_health_profile", "get_db_maintenance_status", "get_table_lifecycle_timeline", "list_changes", "get_change", "run_change_preflight",
			"list_governance_windows", "list_runbooks", "get_runbook", "dry_run_runbook",
			"get_sre_metrics", "list_service_slos", "list_discovery_runs",
			"get_service_investigation", "get_deployment_investigation",
			"list_investigations", "get_investigation",
			"get_postmortem_draft", "save_postmortem_draft",
		}
	case ActionConsoleAssistant:
		// nil leaves --allowed-tools unset so controlhub-mcp exposes all 42 governed
		// read-only and draft tools (strictly enforced server-side by personal token scopes).
		return nil
	default:
		return nil
	}
}

func (c MCPConfig) WithAllowedTools(tools []string) MCPConfig {
	c.AllowedTools = append([]string(nil), tools...)
	c.Args = effectiveMCPArgs(c)
	return c
}

func effectiveMCPArgs(cfg MCPConfig) []string {
	args := make([]string, 0, len(cfg.Args)+1)
	for i := 0; i < len(cfg.Args); i++ {
		if cfg.Args[i] == "--allowed-tools" {
			i++
			continue
		}
		if strings.HasPrefix(cfg.Args[i], "--allowed-tools=") {
			continue
		}
		args = append(args, cfg.Args[i])
	}
	if len(cfg.AllowedTools) > 0 {
		args = append(args, "--allowed-tools="+strings.Join(cfg.AllowedTools, ","))
	}
	return args
}

func (c MCPConfig) Configured() bool {
	return c.Command != "" && c.URL != "" && c.PersonalToken != ""
}

func (c MCPConfig) String() string {
	return fmt.Sprintf("MCPConfig{Command:%q, URL:%q, Configured:%t}", c.Command, c.URL, c.Configured())
}

type SessionStartRequest struct {
	SessionID             string
	WorkspaceDir          string
	EphemeralWorkspace    bool
	Action                Action
	Context               json.RawMessage
	DeveloperInstructions string
	MCPConfig             MCPConfig
	Model                 string
	Effort                string
	Ephemeral             *bool
}

type TurnStartRequest struct {
	TurnID  string
	Prompt  string
	Context json.RawMessage
}

type SessionCallbacks interface {
	Emit(event BridgeEvent)
	RequestApproval(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error)
}

type CallbackFuncs struct {
	EmitFunc            func(event BridgeEvent)
	RequestApprovalFunc func(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error)
}

func (c CallbackFuncs) Emit(event BridgeEvent) {
	if c.EmitFunc != nil {
		c.EmitFunc(event)
	}
}

func (c CallbackFuncs) RequestApproval(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
	if c.RequestApprovalFunc != nil {
		return c.RequestApprovalFunc(ctx, req)
	}
	return ApprovalDecision{Decision: ApprovalDecline}, errors.New("approval handler not configured")
}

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
	type result struct {
		dec ApprovalDecision
		err error
	}
	ch := make(chan result, 1)
	go func() {
		dec, err := cb.RequestApproval(ctx, req)
		ch <- result{dec: dec, err: err}
	}()
	select {
	case res := <-ch:
		return res.dec, res.err
	case <-ctx.Done():
		return ApprovalDecision{Decision: ApprovalCancel}, ctx.Err()
	}
}

type SessionHandle interface {
	StartTurn(ctx context.Context, req TurnStartRequest) (string, error)
	CancelTurn(ctx context.Context, turnID string) error
	Close(ctx context.Context) error
}

type Runtime interface {
	ID() string
	DisplayName() string
	Available() (bool, string)
	StartSession(ctx context.Context, req SessionStartRequest, callbacks SessionCallbacks) (SessionHandle, error)
}

type AdapterInfo struct {
	ID                      string   `json:"id"`
	DisplayName             string   `json:"displayName"`
	Available               bool     `json:"available"`
	UnavailableReason       string   `json:"unavailableReason,omitempty"`
	CLIVersion              string   `json:"cliVersion,omitempty"`
	SupportsModelSelection  bool     `json:"supportsModelSelection,omitempty"`
	SupportsEffort          bool     `json:"supportsEffort,omitempty"`
	SupportsEphemeralToggle bool     `json:"supportsEphemeralToggle,omitempty"`
	DefaultModel            string   `json:"defaultModel,omitempty"`
	AvailableModels         []string `json:"availableModels,omitempty"`
}

type HealthResponse struct {
	OK                bool          `json:"ok"`
	ProtocolVersion   string        `json:"protocolVersion"`
	BridgeVersion     string        `json:"bridgeVersion"`
	PairingAvailable  bool          `json:"pairingAvailable"`
	PersistentPairing bool          `json:"persistentPairing"`
	Adapters          []AdapterInfo `json:"adapters"`
}

type WorkspaceInfo struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type BridgeCapabilities struct {
	ProtocolVersion      string          `json:"protocolVersion"`
	BridgeVersion        string          `json:"bridgeVersion"`
	MCPConfigured        bool            `json:"mcpConfigured"`
	MCPToolCount         int             `json:"mcpToolCount,omitempty"`
	MCPBinaryAvailable   bool            `json:"mcpBinaryAvailable"`
	MCPUnavailableReason string          `json:"mcpUnavailableReason,omitempty"`
	Adapters             []AdapterInfo   `json:"adapters"`
	Workspaces           []WorkspaceInfo `json:"workspaces"`
}

type ErrorResponse struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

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
	ErrAdapterUnavailable  = errors.New("requested adapter is unavailable")
	ErrReplayGap           = errors.New("requested afterSeq predates the retained event buffer")
	ErrBadRequest          = errors.New("bad request")
)
