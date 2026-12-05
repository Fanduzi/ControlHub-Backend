package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
)

const (
	maxDeploymentEventLength = 128
	maxConclusionLength      = 2000
	maxCaptureTokenLength    = 1024
)

type serviceInvestigationInput struct {
	ServiceID  uint64 `json:"serviceId"`
	Deployment string `json:"deployment,omitempty"`
}

type serviceInvestigationOutput struct {
	model.ServiceInvestigation
	ReviewPath string `json:"reviewPath"`
}

func (c *client) getServiceInvestigation(ctx context.Context, in serviceInvestigationInput) (any, error) {
	if in.ServiceID == 0 {
		return nil, errors.New("serviceId must be a positive integer")
	}
	deployment := strings.TrimSpace(in.Deployment)
	if deployment != "" {
		if len(deployment) > maxDeploymentEventLength || !utf8.ValidString(deployment) || strings.IndexByte(deployment, 0) >= 0 || c.containsToken(deployment) {
			return nil, errors.New("invalid deployment event selector")
		}
	}

	path := fmt.Sprintf("/resources/%d/service-investigation", in.ServiceID)
	if deployment != "" {
		q := url.Values{"deployment": {deployment}}
		path += "?" + q.Encode()
	}

	var out model.ServiceInvestigation
	if err := c.doRequest(ctx, requestOptions{
		method:        http.MethodGet,
		path:          path,
		out:           &out,
		strict:        true,
		requiredScope: model.MachineScopeInvestigationsRead,
	}); err != nil {
		return nil, err
	}
	if out.Service.ServiceID != in.ServiceID || out.EnvironmentID == 0 || out.WindowStart.IsZero() || out.WindowEnd.IsZero() {
		return nil, errors.New("unexpected service investigation response")
	}
	if deployment != "" && (out.Selected == nil || out.Selected.EventID != deployment) {
		return nil, errors.New("unexpected service investigation response")
	}
	if out.Deployments == nil {
		out.Deployments = []model.DeploymentReceipt{}
	}
	if out.Dependencies == nil {
		out.Dependencies = []model.InvestigationDependency{}
	}
	return serviceInvestigationOutput{
		ServiceInvestigation: out,
		ReviewPath:           fmt.Sprintf("/resources/%d#service-investigation", in.ServiceID),
	}, nil
}

type deploymentInvestigationInput struct {
	ResourceID uint64 `json:"resourceId"`
	At         string `json:"at,omitempty"`
}

type deploymentInvestigationOutput struct {
	model.DeploymentInvestigation
	ReviewPath string `json:"reviewPath"`
}

func (c *client) getDeploymentInvestigation(ctx context.Context, in deploymentInvestigationInput) (any, error) {
	if in.ResourceID == 0 {
		return nil, errors.New("resourceId must be a positive integer")
	}
	at := strings.TrimSpace(in.At)
	if at != "" {
		if len(at) > 64 || c.containsToken(at) {
			return nil, errors.New("invalid symptom timestamp")
		}
		parsed, err := time.Parse(time.RFC3339Nano, at)
		if err != nil || parsed.IsZero() {
			return nil, errors.New("at must be a valid RFC3339 timestamp")
		}
	}

	path := fmt.Sprintf("/resources/%d/deployment-investigation", in.ResourceID)
	if at != "" {
		q := url.Values{"at": {at}}
		path += "?" + q.Encode()
	}

	var out model.DeploymentInvestigation
	if err := c.doRequest(ctx, requestOptions{
		method:        http.MethodGet,
		path:          path,
		out:           &out,
		strict:        true,
		requiredScope: model.MachineScopeInvestigationsRead,
	}); err != nil {
		return nil, err
	}
	if out.EnvironmentID == 0 || out.SymptomAt.IsZero() || out.WindowStart.IsZero() || out.Services == nil {
		return nil, errors.New("unexpected deployment investigation response")
	}
	return deploymentInvestigationOutput{
		DeploymentInvestigation: out,
		ReviewPath:              fmt.Sprintf("/resources/%d#deployment-investigation", in.ResourceID),
	}, nil
}

type listInvestigationsInput struct {
	Scope string `json:"scope,omitempty"`
}

func (c *client) listInvestigations(ctx context.Context, in listInvestigationsInput) (any, error) {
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
		return nil, errors.New("scope must be visible or personal")
	}

	var out model.SavedInvestigationRunPage
	if err := c.doRequest(ctx, requestOptions{
		method:        http.MethodGet,
		path:          path,
		out:           &out,
		strict:        true,
		requiredScope: model.MachineScopeInvestigationsRead,
	}); err != nil {
		return nil, err
	}
	if out.Items == nil {
		return nil, errors.New("unexpected investigation list response")
	}
	return out, nil
}

type getInvestigationInput struct {
	RunID uint64 `json:"runId"`
}

type savedInvestigationOutput struct {
	model.SavedInvestigationRun
	ReviewPath string `json:"reviewPath"`
}

func (c *client) getInvestigation(ctx context.Context, in getInvestigationInput) (any, error) {
	if in.RunID == 0 {
		return nil, errors.New("runId must be a positive integer")
	}

	var out model.SavedInvestigationRun
	if err := c.doRequest(ctx, requestOptions{
		method:        http.MethodGet,
		path:          fmt.Sprintf("/investigations/%d", in.RunID),
		out:           &out,
		strict:        true,
		requiredScope: model.MachineScopeInvestigationsRead,
	}); err != nil {
		return nil, err
	}
	if out.ID != in.RunID || out.ServiceID == 0 {
		return nil, errors.New("unexpected investigation response")
	}
	return savedInvestigationOutput{
		SavedInvestigationRun: out,
		ReviewPath:            fmt.Sprintf("/investigations/%d", out.ID),
	}, nil
}

type saveInvestigationDraftInput struct {
	ServiceID   uint64          `json:"serviceId"`
	Conclusion  string          `json:"conclusion"`
	Evidence    json.RawMessage `json:"evidence"`
	ExecutionID string          `json:"executionId,omitempty"`
}

type saveDraftWireRequest struct {
	Deployment   string          `json:"deployment"`
	Conclusion   string          `json:"conclusion"`
	Visibility   string          `json:"visibility"`
	ExecutionID  string          `json:"executionId,omitempty"`
	Evidence     json.RawMessage `json:"evidence"`
	CaptureToken string          `json:"captureToken"`
}

type savedDraftWireResponse struct {
	ID            uint64                        `json:"id"`
	ServiceID     uint64                        `json:"serviceId"`
	EnvironmentID uint64                        `json:"environmentId"`
	Visibility    string                        `json:"visibility"`
	OwnedByCaller *bool                         `json:"ownedByCaller"`
	AuthorLabel   string                        `json:"authorLabel,omitempty"`
	ParentRunID   *uint64                       `json:"parentRunId"`
	Conclusion    string                        `json:"conclusion"`
	Evidence      model.ServiceInvestigation    `json:"evidence"`
	Execution     *model.InvestigationExecution `json:"execution,omitempty"`
	CapturedAt    time.Time                     `json:"capturedAt"`
}

// prepareDraftEvidence strips an optional echoed reviewPath and extracts
// captureToken without re-encoding nested numbers through float64, then
// validates the resulting object strictly against model.ServiceInvestigation.
func (c *client) prepareDraftEvidence(raw json.RawMessage) (model.ServiceInvestigation, string, json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return model.ServiceInvestigation{}, "", nil, errors.New("evidence must be a ServiceInvestigation JSON object")
	}
	if containsTokenInJSONBytes(trimmed, c.token) {
		return model.ServiceInvestigation{}, "", nil, errors.New("invalid investigation evidence")
	}
	var fields map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if dec.Decode(&fields) != nil || dec.Decode(new(any)) != io.EOF || fields == nil {
		return model.ServiceInvestigation{}, "", nil, errors.New("evidence must be a ServiceInvestigation JSON object")
	}
	if rawReviewPath, ok := fields["reviewPath"]; ok {
		var ignored string
		rdec := json.NewDecoder(bytes.NewReader(rawReviewPath))
		if rdec.Decode(&ignored) != nil || rdec.Decode(new(any)) != io.EOF {
			return model.ServiceInvestigation{}, "", nil, errors.New("invalid evidence reviewPath")
		}
		delete(fields, "reviewPath")
	}
	var captureToken string
	if rawToken, ok := fields["captureToken"]; ok {
		tdec := json.NewDecoder(bytes.NewReader(rawToken))
		if tdec.Decode(&captureToken) != nil || tdec.Decode(new(any)) != io.EOF {
			return model.ServiceInvestigation{}, "", nil, errors.New("evidence.captureToken must be a string")
		}
		delete(fields, "captureToken")
	}
	cleanEvidence, err := json.Marshal(fields)
	if err != nil {
		return model.ServiceInvestigation{}, "", nil, errors.New("invalid investigation evidence")
	}
	var parsed model.ServiceInvestigation
	edec := json.NewDecoder(bytes.NewReader(cleanEvidence))
	edec.UseNumber()
	edec.DisallowUnknownFields()
	if edec.Decode(&parsed) != nil || edec.Decode(new(any)) != io.EOF {
		return model.ServiceInvestigation{}, "", nil, errors.New("evidence does not match ServiceInvestigation contract")
	}
	return parsed, strings.TrimSpace(captureToken), json.RawMessage(cleanEvidence), nil
}

func (c *client) saveInvestigationDraft(ctx context.Context, in saveInvestigationDraftInput) (any, error) {
	if in.ServiceID == 0 {
		return nil, errors.New("serviceId must be a positive integer")
	}
	conclusion := strings.TrimSpace(in.Conclusion)
	if conclusion == "" || len(conclusion) > maxConclusionLength || !utf8.ValidString(in.Conclusion) || strings.IndexByte(in.Conclusion, 0) >= 0 || c.containsToken(in.Conclusion) {
		return nil, errors.New("conclusion must be 1 to 2000 characters")
	}
	parsedEvidence, captureToken, cleanEvidence, err := c.prepareDraftEvidence(in.Evidence)
	if err != nil {
		return nil, err
	}
	if parsedEvidence.EnvironmentID == 0 {
		return nil, errors.New("evidence.environmentId must be a positive integer")
	}
	if parsedEvidence.Selected == nil || parsedEvidence.Selected.EventID == "" || len(parsedEvidence.Selected.EventID) > maxDeploymentEventLength {
		return nil, errors.New("evidence.selected with a valid deployment eventId is required")
	}
	if parsedEvidence.Service.ServiceID != in.ServiceID || parsedEvidence.Selected.ServiceID != in.ServiceID {
		return nil, errors.New("evidence serviceId must match serviceId")
	}
	if captureToken == "" || len(captureToken) > maxCaptureTokenLength || c.containsToken(captureToken) {
		return nil, errors.New("evidence.captureToken is required")
	}
	if in.ExecutionID != "" {
		id, err := strconv.ParseUint(in.ExecutionID, 10, 64)
		if err != nil || id == 0 || strconv.FormatUint(id, 10) != in.ExecutionID {
			return nil, errors.New("executionId must be an exact positive decimal ID")
		}
	}

	req := saveDraftWireRequest{
		Deployment:   parsedEvidence.Selected.EventID,
		Conclusion:   conclusion,
		Visibility:   model.InvestigationVisibilityPersonal,
		ExecutionID:  in.ExecutionID,
		Evidence:     cleanEvidence,
		CaptureToken: captureToken,
	}

	var wire savedDraftWireResponse
	if err := c.doRequest(ctx, requestOptions{
		method:         http.MethodPost,
		path:           fmt.Sprintf("/resources/%d/investigations", in.ServiceID),
		body:           req,
		out:            &wire,
		strict:         true,
		requiredScope:  model.MachineScopeInvestigationsDraft,
		unconfirmedErr: errDraftOutcomeUnconfirmed,
	}); err != nil {
		return nil, err
	}
	if wire.ID == 0 ||
		wire.ServiceID != in.ServiceID ||
		wire.Visibility != model.InvestigationVisibilityPersonal ||
		wire.EnvironmentID != parsedEvidence.EnvironmentID ||
		wire.CapturedAt.IsZero() ||
		wire.OwnedByCaller == nil ||
		!*wire.OwnedByCaller ||
		wire.Conclusion != conclusion ||
		wire.Evidence.Service.ServiceID != in.ServiceID ||
		wire.Evidence.EnvironmentID != parsedEvidence.EnvironmentID ||
		(parsedEvidence.Selected != nil && (wire.Evidence.Selected == nil || wire.Evidence.Selected.EventID != parsedEvidence.Selected.EventID)) ||
		(in.ExecutionID != "" && (wire.Execution == nil || wire.Execution.ExecutionID != in.ExecutionID)) ||
		(in.ExecutionID == "" && wire.Execution != nil) {
		return nil, errDraftOutcomeUnconfirmed
	}
	out := model.SavedInvestigationRun{
		ID:            wire.ID,
		ServiceID:     wire.ServiceID,
		EnvironmentID: wire.EnvironmentID,
		Visibility:    wire.Visibility,
		OwnedByCaller: *wire.OwnedByCaller,
		AuthorLabel:   wire.AuthorLabel,
		ParentRunID:   wire.ParentRunID,
		Conclusion:    wire.Conclusion,
		Evidence:      wire.Evidence,
		Execution:     wire.Execution,
		CapturedAt:    wire.CapturedAt,
	}
	return savedInvestigationOutput{
		SavedInvestigationRun: out,
		ReviewPath:            fmt.Sprintf("/investigations/%d", out.ID),
	}, nil
}
