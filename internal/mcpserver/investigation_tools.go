package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fan/controlhub/internal/model"
)

const (
	maxDeploymentEventLength = 128
	maxConclusionLength      = 2000
	maxCaptureTokenLength    = 1024
)

type serviceInvestigationInput struct {
	ServiceID  uint64 `json:"serviceId" jsonschema:"Service resource ID to investigate"`
	Deployment string `json:"deployment,omitempty" jsonschema:"Optional deployment event ID within the 24-hour window (max 128 chars)"`
}

type serviceInvestigationOutput struct {
	model.ServiceInvestigation
	ReviewPath string `json:"reviewPath"`
}

func (u *Upstream) getServiceInvestigation(ctx context.Context, _ *mcp.CallToolRequest, in serviceInvestigationInput) (*mcp.CallToolResult, serviceInvestigationOutput, error) {
	var empty serviceInvestigationOutput
	if in.ServiceID == 0 {
		return nil, empty, errors.New("serviceId must be a positive integer")
	}
	deployment := strings.TrimSpace(in.Deployment)
	if deployment != "" {
		if len(deployment) > maxDeploymentEventLength || !utf8.ValidString(deployment) || strings.IndexByte(deployment, 0) >= 0 || u.containsToken(deployment) {
			return nil, empty, errors.New("invalid deployment event selector")
		}
	}

	path := fmt.Sprintf("/resources/%d/service-investigation", in.ServiceID)
	if deployment != "" {
		q := url.Values{"deployment": {deployment}}
		path += "?" + q.Encode()
	}

	var out model.ServiceInvestigation
	if err := u.doRequest(ctx, requestOptions{
		method:        http.MethodGet,
		path:          path,
		out:           &out,
		strict:        true,
		requiredScope: model.MachineScopeInvestigationsRead,
	}); err != nil {
		return nil, empty, err
	}
	if out.Service.ServiceID != in.ServiceID || out.EnvironmentID == 0 || out.WindowStart.IsZero() || out.WindowEnd.IsZero() {
		return nil, empty, errors.New("unexpected service investigation response")
	}
	if deployment != "" && (out.Selected == nil || out.Selected.EventID != deployment) {
		return nil, empty, errors.New("unexpected service investigation response")
	}
	if out.Deployments == nil {
		out.Deployments = []model.DeploymentReceipt{}
	}
	if out.Dependencies == nil {
		out.Dependencies = []model.InvestigationDependency{}
	}
	return nil, serviceInvestigationOutput{
		ServiceInvestigation: out,
		ReviewPath:           fmt.Sprintf("/resources/%d#service-investigation", in.ServiceID),
	}, nil
}

type deploymentInvestigationInput struct {
	ResourceID uint64 `json:"resourceId" jsonschema:"Database instance or database cluster resource ID"`
	At         string `json:"at,omitempty" jsonschema:"Optional RFC3339 symptom timestamp"`
}

type deploymentInvestigationOutput struct {
	model.DeploymentInvestigation
	ReviewPath string `json:"reviewPath"`
}

func (u *Upstream) getDeploymentInvestigation(ctx context.Context, _ *mcp.CallToolRequest, in deploymentInvestigationInput) (*mcp.CallToolResult, deploymentInvestigationOutput, error) {
	var empty deploymentInvestigationOutput
	if in.ResourceID == 0 {
		return nil, empty, errors.New("resourceId must be a positive integer")
	}
	at := strings.TrimSpace(in.At)
	if at != "" {
		if len(at) > 64 || u.containsToken(at) {
			return nil, empty, errors.New("invalid symptom timestamp")
		}
		parsed, err := time.Parse(time.RFC3339Nano, at)
		if err != nil || parsed.IsZero() {
			return nil, empty, errors.New("at must be a valid RFC3339 timestamp")
		}
	}

	path := fmt.Sprintf("/resources/%d/deployment-investigation", in.ResourceID)
	if at != "" {
		q := url.Values{"at": {at}}
		path += "?" + q.Encode()
	}

	var out model.DeploymentInvestigation
	if err := u.doRequest(ctx, requestOptions{
		method:        http.MethodGet,
		path:          path,
		out:           &out,
		strict:        true,
		requiredScope: model.MachineScopeInvestigationsRead,
	}); err != nil {
		return nil, empty, err
	}
	if out.EnvironmentID == 0 || out.SymptomAt.IsZero() || out.WindowStart.IsZero() || out.Services == nil {
		return nil, empty, errors.New("unexpected deployment investigation response")
	}
	return nil, deploymentInvestigationOutput{
		DeploymentInvestigation: out,
		ReviewPath:              fmt.Sprintf("/resources/%d#deployment-investigation", in.ResourceID),
	}, nil
}

type listInvestigationsInput struct {
	Scope string `json:"scope,omitempty" jsonschema:"Investigation list scope: visible (default; your runs plus shared runs) or personal (your runs only)"`
}

func (u *Upstream) listInvestigations(ctx context.Context, _ *mcp.CallToolRequest, in listInvestigationsInput) (*mcp.CallToolResult, model.SavedInvestigationRunPage, error) {
	var empty model.SavedInvestigationRunPage
	scope := strings.TrimSpace(in.Scope)
	if scope == "" {
		scope = "visible"
	}
	var path string
	switch scope {
	case "visible":
		path = "/investigations"
	case "personal":
		path = "/me/investigations"
	default:
		return nil, empty, errors.New("scope must be visible or personal")
	}

	var out model.SavedInvestigationRunPage
	if err := u.doRequest(ctx, requestOptions{
		method:        http.MethodGet,
		path:          path,
		out:           &out,
		strict:        true,
		requiredScope: model.MachineScopeInvestigationsRead,
	}); err != nil {
		return nil, empty, err
	}
	if out.Items == nil {
		return nil, empty, errors.New("unexpected investigation list response")
	}
	return nil, out, nil
}

type getInvestigationInput struct {
	RunID uint64 `json:"runId" jsonschema:"Saved investigation run ID"`
}

type savedInvestigationOutput struct {
	model.SavedInvestigationRun
	ReviewPath string `json:"reviewPath"`
}

func (u *Upstream) getInvestigation(ctx context.Context, _ *mcp.CallToolRequest, in getInvestigationInput) (*mcp.CallToolResult, savedInvestigationOutput, error) {
	var empty savedInvestigationOutput
	if in.RunID == 0 {
		return nil, empty, errors.New("runId must be a positive integer")
	}

	var out model.SavedInvestigationRun
	if err := u.doRequest(ctx, requestOptions{
		method:        http.MethodGet,
		path:          fmt.Sprintf("/investigations/%d", in.RunID),
		out:           &out,
		strict:        true,
		requiredScope: model.MachineScopeInvestigationsRead,
	}); err != nil {
		return nil, empty, err
	}
	if out.ID != in.RunID || out.ServiceID == 0 {
		return nil, empty, errors.New("unexpected investigation response")
	}
	return nil, savedInvestigationOutput{
		SavedInvestigationRun: out,
		ReviewPath:            fmt.Sprintf("/investigations/%d", out.ID),
	}, nil
}

// investigationDraftEvidence wraps model.ServiceInvestigation while ignoring an
// echoed reviewPath from get_service_investigation so agents can pass the
// reviewed payload verbatim without tripping additionalProperties validation.
type investigationDraftEvidence struct {
	model.ServiceInvestigation
	ReviewPath string `json:"reviewPath,omitempty" jsonschema:"Optional reviewPath echoed from get_service_investigation; ignored when saving"`
}

type saveInvestigationDraftInput struct {
	ServiceID   uint64                     `json:"serviceId" jsonschema:"Service resource ID whose investigation is being saved"`
	Conclusion  string                     `json:"conclusion" jsonschema:"Draft conclusion (1-2000 trimmed characters)"`
	Evidence    investigationDraftEvidence `json:"evidence" jsonschema:"Reviewed ServiceInvestigation object returned by get_service_investigation, including selected deployment and captureToken"`
	ExecutionID string                     `json:"executionId,omitempty" jsonschema:"Optional exact positive decimal execution ID owned by you on a direct dependency"`
}

func (u *Upstream) saveInvestigationDraft(ctx context.Context, _ *mcp.CallToolRequest, in saveInvestigationDraftInput) (*mcp.CallToolResult, savedInvestigationOutput, error) {
	var empty savedInvestigationOutput
	if in.ServiceID == 0 {
		return nil, empty, errors.New("serviceId must be a positive integer")
	}
	conclusion := strings.TrimSpace(in.Conclusion)
	if conclusion == "" || len(conclusion) > maxConclusionLength || !utf8.ValidString(in.Conclusion) || strings.IndexByte(in.Conclusion, 0) >= 0 || u.containsToken(in.Conclusion) {
		return nil, empty, errors.New("conclusion must be 1 to 2000 characters")
	}
	if in.Evidence.Selected == nil || in.Evidence.Selected.EventID == "" || len(in.Evidence.Selected.EventID) > maxDeploymentEventLength {
		return nil, empty, errors.New("evidence.selected with a valid deployment eventId is required")
	}
	if in.Evidence.Service.ServiceID != in.ServiceID || in.Evidence.Selected.ServiceID != in.ServiceID {
		return nil, empty, errors.New("evidence serviceId must match serviceId")
	}
	captureToken := strings.TrimSpace(in.Evidence.CaptureToken)
	if captureToken == "" || len(captureToken) > maxCaptureTokenLength || u.containsToken(captureToken) {
		return nil, empty, errors.New("evidence.captureToken is required")
	}
	if in.ExecutionID != "" {
		id, err := strconv.ParseUint(in.ExecutionID, 10, 64)
		if err != nil || id == 0 || strconv.FormatUint(id, 10) != in.ExecutionID {
			return nil, empty, errors.New("executionId must be an exact positive decimal ID")
		}
	}

	evidenceCopy := in.Evidence.ServiceInvestigation
	evidenceCopy.CaptureToken = ""
	req := model.SaveInvestigationRequest{
		Deployment:   evidenceCopy.Selected.EventID,
		Conclusion:   conclusion,
		Visibility:   model.InvestigationVisibilityPersonal,
		ExecutionID:  in.ExecutionID,
		Evidence:     &evidenceCopy,
		CaptureToken: captureToken,
	}

	var out model.SavedInvestigationRun
	if err := u.doRequest(ctx, requestOptions{
		method:         http.MethodPost,
		path:           fmt.Sprintf("/resources/%d/investigations", in.ServiceID),
		body:           req,
		out:            &out,
		strict:         true,
		requiredScope:  model.MachineScopeInvestigationsDraft,
		unconfirmedErr: errDraftOutcomeUnconfirmed,
	}); err != nil {
		return nil, empty, err
	}
	if out.ID == 0 || out.ServiceID != in.ServiceID || out.Visibility != model.InvestigationVisibilityPersonal {
		return nil, empty, errors.New("unexpected investigation draft response")
	}
	return nil, savedInvestigationOutput{
		SavedInvestigationRun: out,
		ReviewPath:            fmt.Sprintf("/investigations/%d", out.ID),
	}, nil
}
