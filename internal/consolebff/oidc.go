package consolebff

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/oidc"
	"github.com/fan/controlhub/internal/service"
)

const (
	oidcTxCookieName     = "controlhub.oidc-tx"
	oidcTxMaxAgeSeconds  = 5 * 60
	oidcTxSealVersion    = "oidc1"
	oidcCallbackTimeout  = 15 * time.Second
	oidcDefaultReturnURL = "/overview"
)

// OIDCProvider is the narrow OIDC client port consumed by the Console BFF.
type OIDCProvider interface {
	DisplayName() string
	AuthorizationURL(ctx context.Context, state, nonce, codeChallenge string) (string, error)
	ExchangeAndVerify(ctx context.Context, code, codeVerifier, expectedNonce string) (oidc.VerifiedIdentity, error)
}

// OIDCSessionIssuer maps a verified OIDC email to a pre-provisioned active
// ControlHub operator session without auto-provisioning or privilege escalation.
type OIDCSessionIssuer interface {
	LoginOIDCEmailContext(ctx context.Context, verifiedEmail string) (*model.LoginResponse, string, error)
}

// OIDCAuthAuditor records auth.oidc.login and auth.oidc.role_synced events.
type OIDCAuthAuditor interface {
	EmitAuthAudit(eventType, result string, actorUserID *uint64, targetResourceID *uint64) error
}

// OIDCRoleSyncer updates an existing active pre-provisioned user's role from
// verified OIDC group claims before issuing the operator session token.
type OIDCRoleSyncer interface {
	SyncOIDCRoleByEmailContext(ctx context.Context, verifiedEmail, desiredRole string) (changed bool, effectiveRole string, userID uint64, err error)
}

// OIDCTeamSyncer reconciles ONLY source='oidc' rows in team_members for a
// verified pre-provisioned active user during OIDC login.
type OIDCTeamSyncer interface {
	SyncOIDCTeamsByEmailContext(ctx context.Context, verifiedEmail string, teamSlugs []string) error
}

// WithOIDC wires optional OIDC/SSO login endpoints into the Console BFF.
// Passing nil provider or issuer leaves OIDC disabled.
func WithOIDC(provider OIDCProvider, issuer OIDCSessionIssuer, auditor OIDCAuthAuditor) Option {
	return func(h *handler) {
		if provider != nil && issuer != nil {
			h.oidcProvider = provider
			h.oidcIssuer = issuer
			h.oidcAuditor = auditor
			if h.oidcRoleSyncer == nil {
				if syncer, ok := issuer.(OIDCRoleSyncer); ok {
					h.oidcRoleSyncer = syncer
				}
			}
		}
	}
}

// WithOIDCRoleSync enables optional OIDC group-to-role synchronization using
// mapping and syncer. When mapping is disabled, OIDC login preserves
// pre-provisioned roles unchanged.
func WithOIDCRoleSync(mapping oidc.GroupRoleMapping, syncer OIDCRoleSyncer) Option {
	return func(h *handler) {
		h.oidcRoleMapping = mapping
		if syncer != nil {
			h.oidcRoleSyncer = syncer
		}
	}
}

// WithOIDCTeamSync enables optional OIDC group-to-team synchronization using
// mapping and syncer (reconciling source='oidc' team_members rows only).
func WithOIDCTeamSync(mapping oidc.GroupTeamMapping, syncer OIDCTeamSyncer) Option {
	return func(h *handler) {
		h.oidcTeamMapping = mapping
		if syncer != nil {
			h.oidcTeamSyncer = syncer
		}
	}
}

// WithOIDCAndRoleSync wires optional OIDC/SSO login alongside optional
// group-to-role synchronization. When mapping is disabled, behavior matches WithOIDC.
func WithOIDCAndRoleSync(provider OIDCProvider, issuer OIDCSessionIssuer, auditor OIDCAuthAuditor, mapping oidc.GroupRoleMapping, syncer OIDCRoleSyncer) Option {
	return func(h *handler) {
		WithOIDC(provider, issuer, auditor)(h)
		if mapping.Enabled() {
			WithOIDCRoleSync(mapping, syncer)(h)
		}
	}
}

// WithOIDCAndGroupSync wires OIDC/SSO login alongside optional group-to-role
// and group-to-team synchronization.
func WithOIDCAndGroupSync(
	provider OIDCProvider,
	issuer OIDCSessionIssuer,
	auditor OIDCAuthAuditor,
	roleMapping oidc.GroupRoleMapping,
	roleSyncer OIDCRoleSyncer,
	teamMapping oidc.GroupTeamMapping,
	teamSyncer OIDCTeamSyncer,
) Option {
	return func(h *handler) {
		WithOIDCAndRoleSync(provider, issuer, auditor, roleMapping, roleSyncer)(h)
		if teamMapping.Enabled() {
			WithOIDCTeamSync(teamMapping, teamSyncer)(h)
		}
	}
}

type oidcTxPayload struct {
	State        string `json:"state"`
	Nonce        string `json:"nonce"`
	CodeVerifier string `json:"codeVerifier"`
	From         string `json:"from"`
	IAT          int64  `json:"iat"`
	EXP          int64  `json:"exp"`
}

func (h *handler) handleAuthMethods(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.Header().Set("Cache-Control", "no-store")
		writeBFFJSON(w, http.StatusMethodNotAllowed, "method-not-allowed")
		return
	}
	type oidcInfo struct {
		Enabled     bool   `json:"enabled"`
		DisplayName string `json:"displayName,omitempty"`
	}
	resp := struct {
		Local bool     `json:"local"`
		OIDC  oidcInfo `json:"oidc"`
	}{
		Local: true,
		OIDC:  oidcInfo{Enabled: false},
	}
	if h.oidcProvider != nil && h.oidcIssuer != nil {
		resp.OIDC = oidcInfo{
			Enabled:     true,
			DisplayName: h.oidcProvider.DisplayName(),
		}
	}
	writeJSONNoStore(w, http.StatusOK, resp)
}

func (h *handler) handleOIDCStart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeBFFJSON(w, http.StatusMethodNotAllowed, "method-not-allowed")
		return
	}
	if h.oidcProvider == nil || h.oidcIssuer == nil {
		writeBFFJSON(w, http.StatusNotFound, "not-found")
		return
	}
	cfg, ok := h.loadConfig()
	if !ok {
		writeBFFJSON(w, http.StatusServiceUnavailable, "service-unavailable")
		return
	}

	state, err := oidc.RandomURLSafe(24)
	if err != nil {
		http.Redirect(w, r, "/login?reason=oidc-failed", http.StatusSeeOther)
		return
	}
	nonce, err := oidc.RandomURLSafe(24)
	if err != nil {
		http.Redirect(w, r, "/login?reason=oidc-failed", http.StatusSeeOther)
		return
	}
	verifier, challenge, err := oidc.GeneratePKCE()
	if err != nil {
		http.Redirect(w, r, "/login?reason=oidc-failed", http.StatusSeeOther)
		return
	}

	from := sanitizeReturnPath(r.URL.Query().Get("from"))
	ctx, cancel := context.WithTimeout(r.Context(), oidcCallbackTimeout)
	defer cancel()

	authURL, err := h.oidcProvider.AuthorizationURL(ctx, state, nonce, challenge)
	if err != nil {
		http.Redirect(w, r, "/login?reason=oidc-failed", http.StatusSeeOther)
		return
	}

	sealedTx, err := sealOIDCTx(oidcTxPayload{
		State:        state,
		Nonce:        nonce,
		CodeVerifier: verifier,
		From:         from,
	}, cfg, h.now())
	if err != nil {
		http.Redirect(w, r, "/login?reason=oidc-failed", http.StatusSeeOther)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     oidcTxCookieName,
		Value:    sealedTx,
		Path:     "/api/operator-session/oidc",
		HttpOnly: true,
		Secure:   cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   oidcTxMaxAgeSeconds,
	})
	http.Redirect(w, r, authURL, http.StatusFound)
}

func (h *handler) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeBFFJSON(w, http.StatusMethodNotAllowed, "method-not-allowed")
		return
	}
	if h.oidcProvider == nil || h.oidcIssuer == nil {
		writeBFFJSON(w, http.StatusNotFound, "not-found")
		return
	}
	cfg, ok := h.loadConfig()
	if !ok {
		writeBFFJSON(w, http.StatusServiceUnavailable, "service-unavailable")
		return
	}

	// Always clear the single-use OIDC transaction cookie regardless of outcome.
	clearOIDCTxCookie(w, cfg.SecureCookies)

	if r.URL.Query().Get("error") != "" {
		h.emitOIDCAudit("rejected", nil)
		http.Redirect(w, r, "/login?reason=oidc-failed", http.StatusSeeOther)
		return
	}
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	if code == "" || state == "" {
		h.emitOIDCAudit("rejected", nil)
		http.Redirect(w, r, "/login?reason=oidc-failed", http.StatusSeeOther)
		return
	}

	txCookie, err := r.Cookie(oidcTxCookieName)
	if err != nil || txCookie.Value == "" {
		h.emitOIDCAudit("rejected", nil)
		http.Redirect(w, r, "/login?reason=oidc-failed", http.StatusSeeOther)
		return
	}
	tx, ok := unsealOIDCTx(txCookie.Value, cfg, h.now())
	if !ok || subtle.ConstantTimeCompare([]byte(tx.State), []byte(state)) != 1 {
		h.emitOIDCAudit("rejected", nil)
		http.Redirect(w, r, "/login?reason=oidc-failed", http.StatusSeeOther)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), oidcCallbackTimeout)
	defer cancel()

	verified, err := h.oidcProvider.ExchangeAndVerify(ctx, code, tx.CodeVerifier, tx.Nonce)
	if err != nil {
		h.emitOIDCAudit("rejected", nil)
		http.Redirect(w, r, "/login?reason=oidc-failed", http.StatusSeeOther)
		return
	}

	if h.oidcRoleMapping.Enabled() && h.oidcRoleSyncer != nil {
		if desiredRole, matched := h.oidcRoleMapping.ResolveRole(verified.Groups); matched {
			_, _, syncedUserID, syncErr := h.oidcRoleSyncer.SyncOIDCRoleByEmailContext(ctx, verified.Email, desiredRole)
			if syncErr != nil {
				switch {
				case errors.Is(syncErr, service.ErrLastAdminProtected):
					// Safeguard: never demote the last active administrator.
					// Keep their existing admin role intact and record the refusal.
					var actorID *uint64
					if syncedUserID != 0 {
						id := syncedUserID
						actorID = &id
					}
					h.emitOIDCRoleSyncAudit("rejected", actorID)
				case errors.Is(syncErr, service.ErrInvalidCredentials):
					// Missing or disabled account will fail closed cleanly in LoginOIDCEmailContext.
				default:
					h.emitOIDCAudit("rejected", nil)
					http.Redirect(w, r, "/login?reason=oidc-failed", http.StatusSeeOther)
					return
				}
			}
		}
	}

	if h.oidcTeamMapping.Enabled() && h.oidcTeamSyncer != nil && verified.GroupsPresent {
		teamSlugs := h.oidcTeamMapping.ResolveTeamSlugs(verified.Groups)
		if syncErr := h.oidcTeamSyncer.SyncOIDCTeamsByEmailContext(ctx, verified.Email, teamSlugs); syncErr != nil && !errors.Is(syncErr, service.ErrInvalidCredentials) {
			h.emitOIDCAudit("rejected", nil)
			http.Redirect(w, r, "/login?reason=oidc-failed", http.StatusSeeOther)
			return
		}
	}

	loginResp, canonicalEmail, err := h.oidcIssuer.LoginOIDCEmailContext(ctx, verified.Email)
	if err != nil || loginResp == nil || loginResp.Token == "" {
		h.emitOIDCAudit("rejected", nil)
		http.Redirect(w, r, "/login?reason=oidc-account-unavailable", http.StatusSeeOther)
		return
	}

	displayName := verified.DisplayName
	if loginResp.DisplayName != "" {
		displayName = loginResp.DisplayName
	}
	sealed, err := Seal(SessionPayload{
		Token:       loginResp.Token,
		Role:        loginResp.Role,
		UserID:      loginResp.UserID,
		Email:       canonicalEmail,
		DisplayName: displayName,
		AvatarKey:   loginResp.AvatarKey,
	}, cfg, h.now())
	if err != nil {
		h.emitOIDCAudit("rejected", nil)
		http.Redirect(w, r, "/login?reason=oidc-failed", http.StatusSeeOther)
		return
	}

	h.emitOIDCAudit("succeeded", &loginResp.UserID)
	setSessionCookie(w, sealed, cfg.SecureCookies, SessionMaxAgeSeconds)
	http.Redirect(w, r, sanitizeReturnPath(tx.From), http.StatusSeeOther)
}

func (h *handler) emitOIDCAudit(result string, actorUserID *uint64) {
	if h.oidcAuditor != nil {
		_ = h.oidcAuditor.EmitAuthAudit("auth.oidc.login", result, actorUserID, nil)
	}
}

func (h *handler) emitOIDCRoleSyncAudit(result string, actorUserID *uint64) {
	if h.oidcAuditor != nil {
		_ = h.oidcAuditor.EmitAuthAudit("auth.oidc.role_synced", result, actorUserID, nil)
	}
}

func clearOIDCTxCookie(w http.ResponseWriter, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     oidcTxCookieName,
		Value:    "",
		Path:     "/api/operator-session/oidc",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
		Expires:  time.Unix(0, 0).UTC(),
	})
}

func sanitizeReturnPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "//") || strings.ContainsAny(trimmed, "\\\r\n") {
		return oidcDefaultReturnURL
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme != "" || u.Host != "" || !strings.HasPrefix(u.Path, "/") {
		return oidcDefaultReturnURL
	}
	if u.Path == "/login" || strings.HasPrefix(u.Path, "/api/") {
		return oidcDefaultReturnURL
	}
	return u.RequestURI()
}

func sealOIDCTx(tx oidcTxPayload, cfg Config, now time.Time) (string, error) {
	if len(cfg.ActiveKey) != 32 {
		return "", errors.New("invalid active key")
	}
	iat := now.Unix()
	tx.IAT = iat
	tx.EXP = iat + oidcTxMaxAgeSeconds
	plaintext, err := json.Marshal(tx)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(cfg.ActiveKey)
	if err != nil {
		return "", err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcmNonceLen)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := aead.Seal(nil, nonce, plaintext, []byte(oidcTxSealVersion))
	ciphertext := sealed[:len(sealed)-gcmTagLen]
	tag := sealed[len(sealed)-gcmTagLen:]
	return strings.Join([]string{
		oidcTxSealVersion,
		keyID(cfg.ActiveKey),
		base64.RawURLEncoding.EncodeToString(nonce),
		base64.RawURLEncoding.EncodeToString(ciphertext),
		base64.RawURLEncoding.EncodeToString(tag),
	}, "."), nil
}

func unsealOIDCTx(value string, cfg Config, now time.Time) (oidcTxPayload, bool) {
	parts := strings.Split(value, ".")
	if len(parts) != 5 || parts[0] != oidcTxSealVersion {
		return oidcTxPayload{}, false
	}
	kid := parts[1]
	var key []byte
	if len(cfg.ActiveKey) == 32 && subtle.ConstantTimeCompare([]byte(kid), []byte(keyID(cfg.ActiveKey))) == 1 {
		key = cfg.ActiveKey
	} else if len(cfg.PreviousKey) == 32 && subtle.ConstantTimeCompare([]byte(kid), []byte(keyID(cfg.PreviousKey))) == 1 {
		key = cfg.PreviousKey
	}
	if key == nil {
		return oidcTxPayload{}, false
	}
	nonce, err1 := base64.RawURLEncoding.Strict().DecodeString(parts[2])
	ciphertext, err2 := base64.RawURLEncoding.Strict().DecodeString(parts[3])
	tag, err3 := base64.RawURLEncoding.Strict().DecodeString(parts[4])
	if err1 != nil || err2 != nil || err3 != nil || len(nonce) != gcmNonceLen || len(tag) != gcmTagLen {
		return oidcTxPayload{}, false
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return oidcTxPayload{}, false
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return oidcTxPayload{}, false
	}
	combined := make([]byte, len(ciphertext)+len(tag))
	copy(combined, ciphertext)
	copy(combined[len(ciphertext):], tag)
	plaintext, err := aead.Open(nil, nonce, combined, []byte(oidcTxSealVersion))
	if err != nil {
		return oidcTxPayload{}, false
	}
	var tx oidcTxPayload
	if err := json.Unmarshal(plaintext, &tx); err != nil {
		return oidcTxPayload{}, false
	}
	nowSec := now.Unix()
	if tx.State == "" || tx.Nonce == "" || tx.CodeVerifier == "" ||
		tx.EXP-tx.IAT != oidcTxMaxAgeSeconds || nowSec >= tx.EXP || nowSec < tx.IAT {
		return oidcTxPayload{}, false
	}
	return tx, true
}
