package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/fan/controlhub/internal/metrics"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type ddlRunnerContextKey struct{}

type ddlRunnerAuthAPI interface {
	AuthenticateRunner(ctx context.Context, rawToken, presentedDigest string) (model.DBDDLRunner, error)
}

func withDDLRunnerContext(ctx context.Context, runner model.DBDDLRunner) context.Context {
	return context.WithValue(ctx, ddlRunnerContextKey{}, runner)
}

func ddlRunnerFromContext(ctx context.Context) (model.DBDDLRunner, bool) {
	r, ok := ctx.Value(ddlRunnerContextKey{}).(model.DBDDLRunner)
	return r, ok
}

// requireDDLRunnerAuth enforces strict pull-mode runner authentication using
// Authorization: Bearer chdr_<64-hex> and optional pinned image digest
// verification via X-ControlHub-Runner-Image-Digest. Operator JWTs, chmp_*
// machine tokens, revoked runners, and expired rotation tokens are rejected.
func requireDDLRunnerAuth(svc ddlRunnerAuthAPI, reg *metrics.Registry) func(http.Handler) http.Handler {
	recordRejected := func(p string) {
		if reg == nil {
			return
		}
		switch p {
		case "/ddl-runner/heartbeat":
			reg.RecordDDLRunnerHeartbeat("rejected")
		case "/ddl-runner/claim":
			reg.RecordDDLRunnerClaim("none", "rejected")
		}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if svc == nil {
				recordRejected(r.URL.Path)
				writeJSONError(w, http.StatusUnauthorized, "unauthorized", "DDL runner authentication failed")
				return
			}
			rawAuth := strings.TrimSpace(r.Header.Get("Authorization"))
			if len(rawAuth) <= len("Bearer ") || !strings.EqualFold(rawAuth[:len("Bearer ")], "Bearer ") {
				recordRejected(r.URL.Path)
				writeJSONError(w, http.StatusUnauthorized, "unauthorized", "DDL runner bearer token required")
				return
			}
			token := strings.TrimSpace(rawAuth[len("Bearer "):])
			if !model.IsValidDDLRunnerToken(token) {
				recordRejected(r.URL.Path)
				writeJSONError(w, http.StatusUnauthorized, "unauthorized", "invalid DDL runner bearer token")
				return
			}
			digest := strings.TrimSpace(r.Header.Get(model.DDLRunnerImageDigestHeader))
			runner, err := svc.AuthenticateRunner(r.Context(), token, digest)
			if err != nil {
				recordRejected(r.URL.Path)
				if errors.Is(err, service.ErrDDLRunnerDigestMismatch) {
					writeJSONError(w, http.StatusForbidden, "ddl_runner_digest_mismatch", err.Error())
					return
				}
				writeJSONError(w, http.StatusUnauthorized, "unauthorized", "DDL runner authentication failed")
				return
			}
			next.ServeHTTP(w, r.WithContext(withDDLRunnerContext(r.Context(), runner)))
		})
	}
}
