package agentbridge

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

func (h *codexSessionHandle) handleNotification(method string, params json.RawMessage) {
	h.notifMu.Lock()
	defer h.notifMu.Unlock()
	h.dispatchNotification(method, params)
}

func (h *codexSessionHandle) dispatchNotification(method string, params json.RawMessage) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	if h.starting {
		if len(h.preAckNotifs) < maxCodexPreAckNotifs {
			h.preAckNotifs = append(h.preAckNotifs, codexBufferedNotif{method, append(json.RawMessage(nil), params...)})
		}
		h.mu.Unlock()
		return
	}
	activeTurn, threadID, emitTurnID := h.activeTurnID, h.threadID, cmp.Or(h.activePublicTurnID, h.activeTurnID)
	h.mu.Unlock()
	if activeTurn == "" {
		return
	}

	var meta struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
		Turn     struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	_ = json.Unmarshal(params, &meta)
	if (meta.ThreadID != "" && threadID != "" && meta.ThreadID != threadID) ||
		(cmp.Or(meta.TurnID, meta.Turn.ID) != "" && cmp.Or(meta.TurnID, meta.Turn.ID) != activeTurn) {
		return
	}

	switch method {
	case "turn/started":
		h.mu.Lock()
		dup := h.turnStartedEmitted
		h.turnStartedEmitted = true
		h.mu.Unlock()
		if !dup {
			emitTurnStarted(h.callbacks, h.sessionID, emitTurnID)
		}

	case "item/agentMessage/delta":
		var p struct {
			ItemID string `json:"itemId"`
			Delta  string `json:"delta"`
		}
		if json.Unmarshal(params, &p) != nil || p.Delta == "" {
			return
		}
		h.mu.Lock()
		if p.ItemID != "" {
			h.streamedMessageItems[p.ItemID] = true
		}
		safe := h.streams.Delta("message", p.Delta)
		h.mu.Unlock()
		emitDelta(h.callbacks, h.sessionID, emitTurnID, EventMessageDelta, "message", safe)

	case "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		var p deltaPayload
		if json.Unmarshal(params, &p) != nil || p.Delta == "" {
			return
		}
		source := "reasoning_text"
		if method == "item/reasoning/summaryTextDelta" {
			source = "reasoning_summary"
		}
		h.mu.Lock()
		safe := h.streams.Delta(source, p.Delta)
		h.mu.Unlock()
		emitDelta(h.callbacks, h.sessionID, emitTurnID, EventReasoningDelta, source, safe)

	case "item/started":
		var p struct {
			Item codexThreadItem `json:"item"`
		}
		if json.Unmarshal(params, &p) != nil || p.Item.ID == "" {
			return
		}
		if p.Item.Type == "fileChange" {
			if preview, ok := buildCodexFileChangePreview(p.Item.Changes, h.redactor); ok {
				h.mu.Lock()
				h.fileChanges[p.Item.ID] = preview
				h.mu.Unlock()
			}
		}
		if name, title, kind, ok := h.describeToolItem(p.Item); ok {
			emitToolStarted(h.callbacks, h.redactor, h.sessionID, emitTurnID, p.Item.ID, name, title, kind)
		}

	case "item/mcpToolCall/progress":
		var p struct {
			ItemID  string `json:"itemId"`
			Message string `json:"message"`
		}
		if json.Unmarshal(params, &p) == nil && p.ItemID != "" && strings.TrimSpace(p.Message) != "" {
			emitToolProgress(h.callbacks, h.redactor, h.sessionID, emitTurnID, p.ItemID, p.Message)
		}

	case "item/completed":
		var p struct {
			Item codexThreadItem `json:"item"`
		}
		if json.Unmarshal(params, &p) != nil || p.Item.ID == "" {
			return
		}
		if p.Item.Type == "fileChange" {
			h.mu.Lock()
			delete(h.fileChanges, p.Item.ID)
			h.mu.Unlock()
		}
		if p.Item.Type == "agentMessage" {
			h.mu.Lock()
			already := h.streamedMessageItems[p.Item.ID]
			delete(h.streamedMessageItems, p.Item.ID)
			var safe string
			if !already && p.Item.Text != "" {
				safe = h.streams.Delta("message", p.Item.Text)
			}
			h.mu.Unlock()
			emitDelta(h.callbacks, h.sessionID, emitTurnID, EventMessageDelta, "message", safe)
			return
		}
		if name, _, _, ok := h.describeToolItem(p.Item); ok {
			status, summary := h.codexToolCompletion(p.Item)
			emitToolCompleted(h.callbacks, h.redactor, h.sessionID, emitTurnID, p.Item.ID, name, status, summary)
		}

	case "turn/completed":
		var p struct {
			Turn struct {
				Status string          `json:"status"`
				Error  *codexTurnError `json:"error"`
			} `json:"turn"`
		}
		if json.Unmarshal(params, &p) != nil {
			return
		}
		status := p.Turn.Status
		if status != "completed" && status != "interrupted" && status != "failed" {
			status = "failed"
		}
		h.finishTurn(emitTurnID, status == "failed", status, p.Turn.Error, "turn_failed", "turn failed")

	case "error":
		var p struct {
			WillRetry bool            `json:"willRetry"`
			Error     *codexTurnError `json:"error"`
		}
		if json.Unmarshal(params, &p) == nil && !p.WillRetry {
			h.finishTurn(emitTurnID, true, "", p.Error, "codex_error", "agent reported an error")
		}
	}
}

func (h *codexSessionHandle) finishTurn(emitTurnID string, failed bool, stopReason string, errObj *codexTurnError, fallbackCode, fallbackMsg string) {
	h.mu.Lock()
	if h.activeTurnID == "" {
		h.mu.Unlock()
		return
	}
	flushed := flushStreamEvents(h.sessionID, emitTurnID, h.streams)
	h.activeTurnID, h.activePublicTurnID = "", ""
	clear(h.fileChanges)
	clear(h.streamedMessageItems)
	cancelTurn := h.turnCancel
	h.turnCtx, h.turnCancel = nil, nil
	h.mu.Unlock()

	if cancelTurn != nil {
		cancelTurn()
	}
	for _, ev := range flushed {
		h.callbacks.Emit(ev)
	}
	if failed {
		code := fallbackCode
		if errObj != nil {
			if extracted := extractCodexErrorCode(errObj.CodexErrorInfo); isSafeErrorCode(extracted) {
				code = extracted
			}
		}
		emitTurnFailed(h.callbacks, h.sessionID, emitTurnID, code, fallbackMsg)
		return
	}
	emitTurnCompleted(h.callbacks, h.sessionID, emitTurnID, stopReason)
}

func (h *codexSessionHandle) waitForActiveApprovalTurn(ctx context.Context, threadID, turnID string) (string, bool) {
	for {
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			return "", false
		}
		if h.starting && h.startDoneCh != nil {
			ch := h.startDoneCh
			h.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return "", false
			case <-h.sessionCtx.Done():
				return "", false
			}
		}
		matched := threadID != "" && turnID != "" && threadID == h.threadID && turnID == h.activeTurnID
		emitTurnID := cmp.Or(h.activePublicTurnID, h.activeTurnID)
		h.mu.Unlock()
		return emitTurnID, matched
	}
}

func (h *codexSessionHandle) handleServerRequest(ctx context.Context, method string, params json.RawMessage) (any, *rpcError) {
	switch method {
	case "item/commandExecution/requestApproval":
		var p struct {
			ThreadID               string          `json:"threadId"`
			TurnID                 string          `json:"turnId"`
			Kind                   string          `json:"kind"`
			Command                string          `json:"command"`
			Cwd                    string          `json:"cwd"`
			Reason                 string          `json:"reason"`
			NetworkApprovalContext json.RawMessage `json:"networkApprovalContext"`
			ApprovalID             json.RawMessage `json:"approvalId"`
		}
		if json.Unmarshal(params, &p) != nil || (p.Kind != "" && p.Kind != "command") ||
			hasNonNullJSON(p.NetworkApprovalContext) || hasNonNullJSON(p.ApprovalID) {
			return map[string]any{"decision": "decline"}, nil
		}
		emitTurnID, ok := h.waitForActiveApprovalTurn(ctx, p.ThreadID, p.TurnID)
		if !ok || strings.TrimSpace(p.Command) == "" || strings.TrimSpace(p.Cwd) == "" {
			return map[string]any{"decision": "decline"}, nil
		}
		cmdText, cwdText := h.redactor.scrubString(p.Command), h.redactor.scrubString(p.Cwd)
		detail := "Command: " + cmdText + "\nCwd: " + cwdText
		if reason := h.redactor.scrubString(strings.TrimSpace(p.Reason)); reason != "" {
			detail += "\n\nReason: " + truncateText(reason, 512)
		}
		return h.runApproval(ctx, ApprovalRequest{
			TurnID: emitTurnID, Kind: ApprovalKindCommand,
			Title: "Run command: " + truncateText(cmdText, 80), Detail: detail, Command: cmdText, Cwd: cwdText,
		}), nil

	case "item/fileChange/requestApproval":
		var p struct {
			ThreadID  string `json:"threadId"`
			TurnID    string `json:"turnId"`
			ItemID    string `json:"itemId"`
			Reason    string `json:"reason"`
			GrantRoot string `json:"grantRoot"`
		}
		if json.Unmarshal(params, &p) != nil || p.ItemID == "" {
			return map[string]any{"decision": "decline"}, nil
		}
		emitTurnID, ok := h.waitForActiveApprovalTurn(ctx, p.ThreadID, p.TurnID)
		if !ok {
			return map[string]any{"decision": "decline"}, nil
		}
		h.mu.Lock()
		preview, hasPreview := h.fileChanges[p.ItemID]
		h.mu.Unlock()
		if !hasPreview || strings.TrimSpace(preview.Detail) == "" {
			return map[string]any{"decision": "decline"}, nil
		}
		detail := preview.Detail
		if reason := h.redactor.scrubString(strings.TrimSpace(p.Reason)); reason != "" {
			detail += "\n\nReason: " + truncateText(reason, 512)
		}
		if root := h.redactor.scrubString(strings.TrimSpace(p.GrantRoot)); root != "" {
			detail += "\n\nRequested write root: " + truncateText(root, 512)
		}
		return h.runApproval(ctx, ApprovalRequest{
			TurnID: emitTurnID, Kind: ApprovalKindFileChange, Title: preview.Title, Detail: detail,
		}), nil

	case "item/permissions/requestApproval":
		var p struct {
			ThreadID string `json:"threadId"`
			TurnID   string `json:"turnId"`
			ItemID   string `json:"itemId"`
		}
		if json.Unmarshal(params, &p) == nil && p.ItemID != "" {
			if emitTurnID, ok := h.waitForActiveApprovalTurn(ctx, p.ThreadID, p.TurnID); ok {
				emitToolCompleted(h.callbacks, h.redactor, h.sessionID, emitTurnID, p.ItemID, "permissions", "failed", "Denied sandbox permission escalation (read-only policy enforced)")
			}
		}
		return map[string]any{"permissions": map[string]any{}}, nil

	case "execCommandApproval", "applyPatchApproval":
		return map[string]any{"decision": "denied"}, nil

	default:
		return nil, &rpcError{Code: -32601, Message: "Method not found"}
	}
}

func (h *codexSessionHandle) runApproval(ctx context.Context, req ApprovalRequest) map[string]any {
	h.mu.Lock()
	if h.closed || h.activeTurnID == "" || h.turnCtx == nil {
		h.mu.Unlock()
		return map[string]any{"decision": "decline"}
	}
	turnCtx := h.turnCtx
	h.mu.Unlock()

	apprCtx, cancel := context.WithCancel(turnCtx)
	stop := context.AfterFunc(ctx, cancel)
	defer func() {
		stop()
		cancel()
	}()
	dec, err := invokeApprovalCallback(apprCtx, h.callbacks, req)
	return map[string]any{"decision": mapCodexApprovalDecision(dec, err)}
}

type codexFileChangeEntry struct {
	Path string `json:"path"`
	Kind struct {
		Type     string `json:"type"`
		MovePath string `json:"move_path"`
	} `json:"kind"`
	Diff string `json:"diff"`
}

func buildCodexFileChangePreview(changes []codexFileChangeEntry, redactor secretRedactor) (codexFileChangePreview, bool) {
	if len(changes) == 0 {
		return codexFileChangePreview{}, false
	}
	var b strings.Builder
	b.WriteString("Files:\n")
	var first string
	for _, c := range changes {
		if c.Path == "" {
			continue
		}
		label := cmp.Or(c.Kind.Type, "update") + " " + redactor.scrubString(c.Path)
		if c.Kind.MovePath != "" {
			label += " -> " + redactor.scrubString(c.Kind.MovePath)
		}
		if first == "" {
			first = label
		}
		b.WriteString("- " + label + "\n")
		if diff := redactor.scrubString(strings.TrimSpace(c.Diff)); diff != "" {
			b.WriteString(diff + "\n")
		}
	}
	if first == "" {
		return codexFileChangePreview{}, false
	}
	title := "Apply file changes: " + truncateText(first, 80)
	if len(changes) > 1 {
		title = fmt.Sprintf("Apply file changes (%d files): %s", len(changes), truncateText(first, 60))
	}
	return codexFileChangePreview{title, truncateText(strings.TrimSpace(b.String()), maxCodexFileChangeBytes)}, true
}

func hasNonNullJSON(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func mapCodexApprovalDecision(dec ApprovalDecision, err error) string {
	if err != nil {
		if dec.Decision == ApprovalCancel || errors.Is(err, ErrApprovalCanceled) ||
			errors.Is(err, ErrSessionClosed) || errors.Is(err, context.Canceled) {
			return "cancel"
		}
		return "decline"
	}
	switch dec.Decision {
	case ApprovalApprove:
		return "accept"
	case ApprovalCancel:
		return "cancel"
	default:
		return "decline"
	}
}

type codexThreadItem struct {
	ID        string                 `json:"id"`
	Type      string                 `json:"type"`
	Text      string                 `json:"text"`
	Status    string                 `json:"status"`
	Server    string                 `json:"server"`
	Tool      string                 `json:"tool"`
	Namespace string                 `json:"namespace"`
	Command   string                 `json:"command"`
	Query     string                 `json:"query"`
	ExitCode  *int                   `json:"exitCode"`
	Success   *bool                  `json:"success"`
	Error     json.RawMessage        `json:"error"`
	Changes   []codexFileChangeEntry `json:"changes"`
}

type codexTurnError struct {
	Message        string          `json:"message"`
	CodexErrorInfo json.RawMessage `json:"codexErrorInfo"`
}

func (h *codexSessionHandle) describeToolItem(item codexThreadItem) (name, title, kind string, ok bool) {
	join := func(a, b, fb string) string {
		if a != "" && b != "" {
			return a + "." + b
		}
		return cmp.Or(a, b, fb)
	}
	switch item.Type {
	case "mcpToolCall":
		name = join(strings.TrimSpace(item.Server), strings.TrimSpace(item.Tool), "mcpToolCall")
		return name, name, "mcp", true
	case "commandExecution":
		return "commandExecution", cmp.Or(truncateText(h.redactor.scrubString(strings.TrimSpace(item.Command)), 160), "Command execution"), "command", true
	case "fileChange":
		return "fileChange", "File change", "file_change", true
	case "webSearch":
		return "webSearch", cmp.Or(truncateText(h.redactor.scrubString(strings.TrimSpace(item.Query)), 160), "Web search"), "web_search", true
	case "dynamicToolCall":
		name = join(strings.TrimSpace(item.Namespace), strings.TrimSpace(item.Tool), "dynamicToolCall")
		return name, name, "tool", true
	default:
		return "", "", "", false
	}
}

func (h *codexSessionHandle) codexToolCompletion(item codexThreadItem) (status, summary string) {
	hasErr := hasNonNullJSON(item.Error)
	status = "completed"
	if item.Status == "failed" || item.Status == "declined" || hasErr ||
		(item.Type == "dynamicToolCall" && item.Success != nil && !*item.Success) ||
		(item.Type == "commandExecution" && item.ExitCode != nil && *item.ExitCode != 0) {
		status = "failed"
	}
	switch {
	case hasErr:
		summary = "tool call failed"
	case item.Status == "declined":
		summary = "Declined"
	case item.Type == "commandExecution" && item.ExitCode != nil && *item.ExitCode != 0:
		summary = fmt.Sprintf("Exited with status %d", *item.ExitCode)
	}
	return status, summary
}

func isSafeErrorCode(code string) bool {
	if code == "" || len(code) > 64 {
		return false
	}
	for i := 0; i < len(code); i++ {
		if c := code[i]; !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

func extractCodexErrorCode(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return strings.TrimSpace(s)
		}
	}
	if trimmed[0] == '{' {
		var m map[string]json.RawMessage
		if json.Unmarshal(trimmed, &m) == nil {
			for k := range m {
				return strings.TrimSpace(k)
			}
		}
	}
	return ""
}
