package api

import (
	"context"
	"net/http"

	"github.com/fan/controlhub/internal/model"
)

type onboardingSummaryAPI interface {
	GetSummary(ctx context.Context) (model.OnboardingSummaryResponse, error)
}

func handleGetOnboardingSummary(svc onboardingSummaryAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		summary, err := svc.GetSummary(r.Context())
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "failed to load onboarding summary")
			return
		}
		writeJSON(w, http.StatusOK, summary)
	}
}
