// Package version provides the single source of truth for ControlHub's release
// version across binaries, User-Agent headers, installer defaults, and tests.
package version

import "strings"

// Version is the default release version string (bare semver or v-prefixed).
// Release builds may override it via:
//
//	-ldflags "-X github.com/fan/controlhub/internal/version.Version=vX.Y.Z"
var Version = "1.25.2"

// Bare returns the release version without a leading "v" (e.g. "1.25.2").
func Bare() string {
	v := strings.TrimSpace(Version)
	v = strings.TrimPrefix(v, "v")
	if v == "" {
		return "dev"
	}
	return v
}

// Tag returns the v-prefixed release tag (e.g. "v1.25.2") or "dev" for non-semver dev builds.
func Tag() string {
	b := Bare()
	if b == "dev" {
		return "dev"
	}
	return "v" + b
}

// UserAgent formats a standardized ControlHub HTTP User-Agent header value.
func UserAgent(component string) string {
	return component + "/" + Bare()
}
