package oidc

import (
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
)

// Config holds validated OIDC relying-party settings.
type Config struct {
	IssuerURL     string
	ClientID      string
	ClientSecret  string
	DisplayName   string
	Scopes        []string
	RedirectURL   string
	GroupsClaim   string
	AdminGroups   []string
	EditorGroups  []string
	ViewerGroups  []string
	TeamGroupsMap map[string]string
}

// GroupRoleMapping resolves the highest-privilege ControlHub role from
// verified OIDC group claims. When disabled (empty GroupsClaim or no group
// lists configured), ResolveRole always returns ("", false).
type GroupRoleMapping struct {
	GroupsClaim  string
	AdminGroups  []string
	EditorGroups []string
	ViewerGroups []string
}

// GroupTeamMapping resolves ControlHub team slugs from verified OIDC group
// claims. Syncing only adds/removes source='oidc' memberships.
type GroupTeamMapping struct {
	GroupsClaim   string
	TeamGroupsMap map[string]string
}

// RoleMapping returns the optional group-to-role mapping configuration.
func (c Config) RoleMapping() GroupRoleMapping {
	return GroupRoleMapping{
		GroupsClaim:  c.GroupsClaim,
		AdminGroups:  append([]string(nil), c.AdminGroups...),
		EditorGroups: append([]string(nil), c.EditorGroups...),
		ViewerGroups: append([]string(nil), c.ViewerGroups...),
	}
}

// TeamMapping returns the optional group-to-team mapping configuration.
func (c Config) TeamMapping() GroupTeamMapping {
	copied := make(map[string]string, len(c.TeamGroupsMap))
	for k, v := range c.TeamGroupsMap {
		copied[k] = v
	}
	return GroupTeamMapping{
		GroupsClaim:   c.GroupsClaim,
		TeamGroupsMap: copied,
	}
}

// Enabled reports whether optional OIDC group-to-role synchronization is active.
func (m GroupRoleMapping) Enabled() bool {
	return strings.TrimSpace(m.GroupsClaim) != "" &&
		(len(m.AdminGroups) > 0 || len(m.EditorGroups) > 0 || len(m.ViewerGroups) > 0)
}

// Enabled reports whether optional OIDC group-to-team synchronization is active.
func (m GroupTeamMapping) Enabled() bool {
	return strings.TrimSpace(m.GroupsClaim) != "" && len(m.TeamGroupsMap) > 0
}

// ResolveTeamSlugs resolves deduplicated, sorted team slugs matching groups.
func (m GroupTeamMapping) ResolveTeamSlugs(groups []string) []string {
	if !m.Enabled() || len(groups) == 0 {
		return nil
	}
	seen := make(map[string]struct{})
	out := make([]string, 0)
	for _, g := range groups {
		trimmed := strings.TrimSpace(g)
		if trimmed == "" {
			continue
		}
		if slug, ok := m.TeamGroupsMap[trimmed]; ok {
			if _, dup := seen[slug]; !dup {
				seen[slug] = struct{}{}
				out = append(out, slug)
			}
		}
	}
	sort.Strings(out)
	return out
}

// ResolveRole resolves the highest-privilege ControlHub role matching groups
// (admin > editor > viewer). When mapping is disabled or no configured group
// matches, it returns ("", false) so pre-provisioned roles remain unchanged.
func (m GroupRoleMapping) ResolveRole(groups []string) (string, bool) {
	if !m.Enabled() || len(groups) == 0 {
		return "", false
	}
	groupSet := make(map[string]struct{}, len(groups))
	for _, g := range groups {
		trimmed := strings.TrimSpace(g)
		if trimmed != "" {
			groupSet[trimmed] = struct{}{}
		}
	}
	if len(groupSet) == 0 {
		return "", false
	}
	for _, want := range m.AdminGroups {
		if _, ok := groupSet[want]; ok {
			return "admin", true
		}
	}
	for _, want := range m.EditorGroups {
		if _, ok := groupSet[want]; ok {
			return "editor", true
		}
	}
	for _, want := range m.ViewerGroups {
		if _, ok := groupSet[want]; ok {
			return "viewer", true
		}
	}
	return "", false
}

// VerifiedIdentity is the validated identity extracted from an OIDC ID Token.
// Raw tokens are never retained or returned.
type VerifiedIdentity struct {
	Subject       string
	Email         string
	DisplayName   string
	Groups        []string
	GroupsPresent bool
}

// ParseConfig loads optional OIDC configuration from getenv.
// When CONTROLHUB_OIDC_ISSUER is unset and no companion OIDC variables are set,
// it returns (nil, nil) so OIDC stays disabled. Partial or unsafe configuration
// fails closed with ErrInvalidConfig without echoing secrets.
func ParseConfig(getenv func(string) string, consoleOrigin string) (*Config, error) {
	issuerRaw := strings.TrimSpace(getenv("CONTROLHUB_OIDC_ISSUER"))
	clientID := strings.TrimSpace(getenv("CONTROLHUB_OIDC_CLIENT_ID"))
	clientSecret := strings.TrimSpace(getenv("CONTROLHUB_OIDC_CLIENT_SECRET"))
	displayName := strings.TrimSpace(getenv("CONTROLHUB_OIDC_DISPLAY_NAME"))
	scopesRaw := strings.TrimSpace(getenv("CONTROLHUB_OIDC_SCOPES"))
	groupsClaim := strings.TrimSpace(getenv("CONTROLHUB_OIDC_GROUPS_CLAIM"))
	adminGroupsRaw := strings.TrimSpace(getenv("CONTROLHUB_OIDC_ADMIN_GROUPS"))
	editorGroupsRaw := strings.TrimSpace(getenv("CONTROLHUB_OIDC_EDITOR_GROUPS"))
	viewerGroupsRaw := strings.TrimSpace(getenv("CONTROLHUB_OIDC_VIEWER_GROUPS"))
	teamGroupsRaw := strings.TrimSpace(getenv("CONTROLHUB_OIDC_TEAM_GROUPS_MAP"))

	if issuerRaw == "" {
		if clientID != "" || clientSecret != "" || displayName != "" || scopesRaw != "" ||
			groupsClaim != "" || adminGroupsRaw != "" || editorGroupsRaw != "" || viewerGroupsRaw != "" || teamGroupsRaw != "" {
			return nil, fmt.Errorf("%w: CONTROLHUB_OIDC_ISSUER is required when other CONTROLHUB_OIDC_* variables are set", ErrInvalidConfig)
		}
		return nil, nil
	}

	isProduction := getenv("CONTROLHUB_ENVIRONMENT") != "nonproduction"
	issuerURL, err := validateIssuerURL(issuerRaw, isProduction)
	if err != nil {
		return nil, err
	}
	if clientID == "" || hasControlChar(clientID) {
		return nil, fmt.Errorf("%w: CONTROLHUB_OIDC_CLIENT_ID is required", ErrInvalidConfig)
	}
	if hasControlChar(clientSecret) {
		return nil, fmt.Errorf("%w: CONTROLHUB_OIDC_CLIENT_SECRET contains invalid characters", ErrInvalidConfig)
	}

	if displayName == "" {
		displayName = defaultDisplayName
	}
	if !utf8.ValidString(displayName) || utf8.RuneCountInString(displayName) > maxDisplayNameLen || hasControlChar(displayName) {
		return nil, fmt.Errorf("%w: CONTROLHUB_OIDC_DISPLAY_NAME must be valid UTF-8 and at most %d characters", ErrInvalidConfig, maxDisplayNameLen)
	}

	if scopesRaw == "" {
		scopesRaw = defaultScopes
	}
	scopes, err := parseScopes(scopesRaw)
	if err != nil {
		return nil, err
	}

	origin := strings.TrimRight(strings.TrimSpace(consoleOrigin), "/")
	if origin == "" {
		return nil, fmt.Errorf("%w: console origin is required for OIDC callback URL", ErrInvalidConfig)
	}

	if groupsClaim != "" {
		if !utf8.ValidString(groupsClaim) || len(groupsClaim) > 128 || strings.ContainsAny(groupsClaim, " \t\r\n") || hasControlChar(groupsClaim) {
			return nil, fmt.Errorf("%w: CONTROLHUB_OIDC_GROUPS_CLAIM must be a valid claim name", ErrInvalidConfig)
		}
	}
	adminGroups, err := parseGroupList("CONTROLHUB_OIDC_ADMIN_GROUPS", adminGroupsRaw)
	if err != nil {
		return nil, err
	}
	editorGroups, err := parseGroupList("CONTROLHUB_OIDC_EDITOR_GROUPS", editorGroupsRaw)
	if err != nil {
		return nil, err
	}
	viewerGroups, err := parseGroupList("CONTROLHUB_OIDC_VIEWER_GROUPS", viewerGroupsRaw)
	if err != nil {
		return nil, err
	}
	teamGroupsMap, err := ParseTeamGroupsMap(teamGroupsRaw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	if groupsClaim == "" && (len(adminGroups) > 0 || len(editorGroups) > 0 || len(viewerGroups) > 0 || len(teamGroupsMap) > 0) {
		return nil, fmt.Errorf("%w: CONTROLHUB_OIDC_GROUPS_CLAIM is required when OIDC group mappings are configured", ErrInvalidConfig)
	}

	return &Config{
		IssuerURL:     issuerURL,
		ClientID:      clientID,
		ClientSecret:  clientSecret,
		DisplayName:   displayName,
		Scopes:        scopes,
		RedirectURL:   origin + "/api/operator-session/oidc/callback",
		GroupsClaim:   groupsClaim,
		AdminGroups:   adminGroups,
		EditorGroups:  editorGroups,
		ViewerGroups:  viewerGroups,
		TeamGroupsMap: teamGroupsMap,
	}, nil
}

// ParseTeamGroupsMap parses CONTROLHUB_OIDC_TEAM_GROUPS_MAP in either JSON
// object form (`{"idp-group":"team-slug"}`) or comma-separated key=value form
// (`idp-group=team-slug,idp-group-2=team-slug-2`).
func ParseTeamGroupsMap(raw string) (map[string]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	out := make(map[string]string)
	if strings.HasPrefix(trimmed, "{") {
		var parsed map[string]string
		if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
			return nil, fmt.Errorf("CONTROLHUB_OIDC_TEAM_GROUPS_MAP must be valid JSON object or group=slug pairs")
		}
		for k, v := range parsed {
			g := strings.TrimSpace(k)
			if g == "" || !utf8.ValidString(g) || len(g) > 128 || hasControlChar(g) {
				return nil, fmt.Errorf("CONTROLHUB_OIDC_TEAM_GROUPS_MAP contains an invalid group name")
			}
			slug, err := model.ValidateTeamSlug(v)
			if err != nil {
				return nil, fmt.Errorf("CONTROLHUB_OIDC_TEAM_GROUPS_MAP: %v", err)
			}
			out[g] = slug
		}
		return out, nil
	}
	for _, entry := range strings.Split(trimmed, ",") {
		part := strings.TrimSpace(entry)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			return nil, fmt.Errorf("CONTROLHUB_OIDC_TEAM_GROUPS_MAP entries must use group=team-slug syntax")
		}
		g := strings.TrimSpace(k)
		if g == "" || !utf8.ValidString(g) || len(g) > 128 || hasControlChar(g) {
			return nil, fmt.Errorf("CONTROLHUB_OIDC_TEAM_GROUPS_MAP contains an invalid group name")
		}
		slug, err := model.ValidateTeamSlug(v)
		if err != nil {
			return nil, fmt.Errorf("CONTROLHUB_OIDC_TEAM_GROUPS_MAP: %v", err)
		}
		out[g] = slug
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func parseGroupList(envName, raw string) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	seen := make(map[string]struct{})
	out := make([]string, 0)
	for _, part := range strings.Split(raw, ",") {
		g := strings.TrimSpace(part)
		if g == "" {
			continue
		}
		if !utf8.ValidString(g) || len(g) > 128 || hasControlChar(g) {
			return nil, fmt.Errorf("%w: %s contains an invalid group name", ErrInvalidConfig, envName)
		}
		if _, dup := seen[g]; dup {
			continue
		}
		seen[g] = struct{}{}
		out = append(out, g)
	}
	return out, nil
}

func validateIssuerURL(raw string, isProduction bool) (string, error) {
	if hasControlChar(raw) || strings.ContainsAny(raw, " \t\r\n") {
		return "", fmt.Errorf("%w: CONTROLHUB_OIDC_ISSUER must be a clean URL", ErrInvalidConfig)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", fmt.Errorf("%w: CONTROLHUB_OIDC_ISSUER must be a valid HTTP(S) URL without credentials, query, or fragment", ErrInvalidConfig)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", fmt.Errorf("%w: CONTROLHUB_OIDC_ISSUER scheme must be https", ErrInvalidConfig)
	}
	if scheme == "http" {
		host := strings.ToLower(u.Hostname())
		if isProduction || (host != "localhost" && host != "127.0.0.1" && host != "::1") {
			return "", fmt.Errorf("%w: CONTROLHUB_OIDC_ISSUER requires https (loopback http allowed only in nonproduction)", ErrInvalidConfig)
		}
	}
	return strings.TrimRight(raw, "/"), nil
}

func parseScopes(raw string) ([]string, error) {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return nil, fmt.Errorf("%w: CONTROLHUB_OIDC_SCOPES cannot be empty", ErrInvalidConfig)
	}
	seen := make(map[string]struct{}, len(fields))
	out := make([]string, 0, len(fields))
	for _, s := range fields {
		if hasControlChar(s) {
			return nil, fmt.Errorf("%w: invalid OIDC scope", ErrInvalidConfig)
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	if _, ok := seen["openid"]; !ok {
		return nil, fmt.Errorf("%w: CONTROLHUB_OIDC_SCOPES must include openid", ErrInvalidConfig)
	}
	if _, ok := seen["email"]; !ok {
		return nil, fmt.Errorf("%w: CONTROLHUB_OIDC_SCOPES must include email", ErrInvalidConfig)
	}
	return out, nil
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}
