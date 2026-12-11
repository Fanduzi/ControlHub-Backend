package service

import (
	"context"

	"github.com/fan/controlhub/internal/model"
)

// PagingDecisionInput carries the correlated scope and labels evaluated by
// PagingGate before triggering or escalating an incident (§3 v1.3.0 lock-in).
type PagingDecisionInput struct {
	ScopeEnvironmentID       *uint64
	ScopeOwnerID             *uint64
	OwningTeamID             *uint64
	ResourceID               *uint64
	AlertSeverity            string
	Labels                   map[string]string
	ActiveSilences           []model.AlertSilence
	ActiveMaintenanceWindows []model.GovernanceWindow
}

// PagingDecision reports whether paging should proceed or be suppressed,
// along with suppression provenance persisted onto alerts/incidents.
type PagingDecision struct {
	Page            bool
	SuppressionKind string
	SuppressedByID  *uint64
	Reason          string
}

// PagingGate is the single decision seam routing every alert/incident paging
// decision. Evaluates active scoped alert_silences and active maintenance_window
// rows with suppress_alerts=true. A change_freeze MUST NEVER suppress alerts
// ([W1-P0-1]).
type PagingGate interface {
	Decide(ctx context.Context, in PagingDecisionInput) (PagingDecision, error)
}

// DefaultPagingGate evaluates active scoped silence windows and opt-in
// maintenance windows against the correlated alert scope and label matchers.
type DefaultPagingGate struct{}

// Decide checks whether any active suppression window matches in.
func (DefaultPagingGate) Decide(_ context.Context, in PagingDecisionInput) (PagingDecision, error) {
	for i := range in.ActiveSilences {
		s := &in.ActiveSilences[i]
		// Defense-in-depth ([W1-P0-1]): never suppress paging for a change_freeze record.
		if s.Kind == model.SuppressionKindChangeFreeze {
			continue
		}
		if !silenceMatchesScope(s, in) {
			continue
		}
		if s.Severity != nil && *s.Severity != in.AlertSeverity {
			continue
		}
		matched := true
		for k, wantVal := range s.Matchers {
			if in.Labels[k] != wantVal {
				matched = false
				break
			}
		}
		if matched {
			id := s.ID
			kind := s.Kind
			if kind == "" {
				kind = model.SuppressionKindSilence
			}
			return PagingDecision{
				Page:            false,
				SuppressionKind: kind,
				SuppressedByID:  &id,
				Reason:          s.Name,
			}, nil
		}
	}

	// Evaluate active maintenance_window governance windows ONLY when
	// suppress_alerts == true. Explicitly skip change_freeze ([W1-P0-1]).
	for i := range in.ActiveMaintenanceWindows {
		w := &in.ActiveMaintenanceWindows[i]
		if w.WindowKind != model.GovernanceWindowKindMaintenance || !w.SuppressAlerts || w.CancelledAt != nil {
			continue
		}
		if !governanceWindowMatchesAlertScope(w, in) {
			continue
		}
		id := w.ID
		return PagingDecision{
			Page:            false,
			SuppressionKind: model.SuppressionKindMaintenanceWindow,
			SuppressedByID:  &id,
			Reason:          w.Name,
		}, nil
	}

	return PagingDecision{Page: true}, nil
}

func silenceMatchesScope(s *model.AlertSilence, in PagingDecisionInput) bool {
	if s.ScopeEnvironmentID != nil && (in.ScopeEnvironmentID == nil || *in.ScopeEnvironmentID != *s.ScopeEnvironmentID) {
		return false
	}
	if s.ScopeOwnerID != nil && (in.ScopeOwnerID == nil || *in.ScopeOwnerID != *s.ScopeOwnerID) {
		return false
	}
	if s.TeamID != nil && (in.OwningTeamID == nil || *in.OwningTeamID != *s.TeamID) {
		return false
	}
	if s.ResourceID != nil && (in.ResourceID == nil || *in.ResourceID != *s.ResourceID) {
		return false
	}
	return true
}

func governanceWindowMatchesAlertScope(w *model.GovernanceWindow, in PagingDecisionInput) bool {
	if w.ScopeEnvironmentID != nil && (in.ScopeEnvironmentID == nil || *in.ScopeEnvironmentID != *w.ScopeEnvironmentID) {
		return false
	}
	if w.ScopeOwnerID != nil && (in.ScopeOwnerID == nil || *in.ScopeOwnerID != *w.ScopeOwnerID) {
		return false
	}
	if w.TeamID != nil && (in.OwningTeamID == nil || *in.OwningTeamID != *w.TeamID) {
		return false
	}
	if w.ResourceID != nil && (in.ResourceID == nil || *in.ResourceID != *w.ResourceID) {
		return false
	}
	return true
}
