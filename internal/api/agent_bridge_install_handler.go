// Package api provides HTTP handlers for one-click Agent Bridge installer scripts and binary distribution.
package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/version"
)

var defaultAgentBridgeVersion = version.Tag()

const (
	defaultAgentBridgeListenAddr       = "127.0.0.1:4318"
	defaultAgentBridgeReleaseBase      = "https://github.com/Fanduzi/ControlHub-Backend/releases/download"
	agentBridgeInstallScriptPath       = "/agent-bridge/install.sh"
	agentBridgeInstallPs1Path          = "/agent-bridge/install.ps1"
	agentBridgeBinaryFileNamePrefix    = "controlhub-agent-bridge"
	agentBridgeMCPBinaryFileNamePrefix = "controlhub-mcp"
)

// AgentBridgeInstallConfig configures Agent Bridge release metadata and optional
// local self-hosted binary serving.
type AgentBridgeInstallConfig struct {
	Version              string
	BinDir               string
	DefaultListenAddr    string
	GitHubReleaseBaseURL string
}

var (
	agentBridgeAllowedOS = map[string]struct{}{
		"darwin":  {},
		"linux":   {},
		"windows": {},
	}
	agentBridgeAllowedArch = map[string]struct{}{
		"amd64": {},
		"arm64": {},
	}
	agentBridgeSupportedPlatforms = []struct{ osName, arch string }{
		{"darwin", "amd64"},
		{"darwin", "arm64"},
		{"linux", "amd64"},
		{"linux", "arm64"},
		{"windows", "amd64"},
		{"windows", "arm64"},
	}
)

func normalizeAgentBridgeInstallConfig(cfg AgentBridgeInstallConfig) AgentBridgeInstallConfig {
	version := strings.TrimSpace(cfg.Version)
	if !isSafeBridgeVersion(version) {
		version = defaultAgentBridgeVersion
	}
	listenAddr := strings.TrimSpace(cfg.DefaultListenAddr)
	if listenAddr == "" {
		listenAddr = defaultAgentBridgeListenAddr
	}
	releaseBase := strings.TrimRight(strings.TrimSpace(cfg.GitHubReleaseBaseURL), "/")
	if releaseBase == "" {
		releaseBase = defaultAgentBridgeReleaseBase
	}
	return AgentBridgeInstallConfig{
		Version:              version,
		BinDir:               strings.TrimSpace(cfg.BinDir),
		DefaultListenAddr:    listenAddr,
		GitHubReleaseBaseURL: releaseBase,
	}
}

func isSafeBridgeVersion(raw string) bool {
	if raw == "" || len(raw) > 64 {
		return false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

func handleGetAgentBridgeInstallInfo(rawCfg AgentBridgeInstallConfig) http.HandlerFunc {
	cfg := normalizeAgentBridgeInstallConfig(rawCfg)
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		platforms := scanHostedAgentBridgePlatforms(cfg.BinDir)
		writeJSON(w, http.StatusOK, model.AgentBridgeInstallInfoResponse{
			Version:              cfg.Version,
			DefaultListenAddr:    cfg.DefaultListenAddr,
			GitHubReleaseBaseURL: cfg.GitHubReleaseBaseURL,
			HostedPlatforms:      platforms,
			InstallScriptPath:    agentBridgeInstallScriptPath,
			InstallPs1Path:       agentBridgeInstallPs1Path,
		})
	}
}

func handleGetAgentBridgeInstallScript(rawCfg AgentBridgeInstallConfig) http.HandlerFunc {
	cfg := normalizeAgentBridgeInstallConfig(rawCfg)
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		origin, err := resolveAndValidateBridgeOrigin(r)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		script := renderAgentBridgeShellInstaller(cfg, origin)
		w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(script))
	}
}

func handleGetAgentBridgeInstallPs1(rawCfg AgentBridgeInstallConfig) http.HandlerFunc {
	cfg := normalizeAgentBridgeInstallConfig(rawCfg)
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		origin, err := resolveAndValidateBridgeOrigin(r)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		script := renderAgentBridgePowerShellInstaller(cfg, origin)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(script))
	}
}

func handleDownloadAgentBridgeBinary(rawCfg AgentBridgeInstallConfig) http.HandlerFunc {
	cfg := normalizeAgentBridgeInstallConfig(rawCfg)
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		osName := strings.TrimSpace(chi.URLParam(r, "os"))
		arch := strings.TrimSpace(chi.URLParam(r, "arch"))
		if _, ok := agentBridgeAllowedOS[osName]; !ok {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "os must be darwin, linux, or windows")
			return
		}
		if _, ok := agentBridgeAllowedArch[arch]; !ok {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "arch must be amd64 or arm64")
			return
		}
		componentPrefix, err := resolveAgentBridgeBinaryComponent(r)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}

		targetPath, ok := resolveHostedAgentBridgeComponentBinary(cfg.BinDir, componentPrefix, osName, arch)
		if !ok {
			writeJSONError(w, http.StatusNotFound, "not_found", "agent bridge binary not hosted on this server")
			return
		}
		f, err := os.Open(targetPath)
		if err != nil {
			writeJSONError(w, http.StatusNotFound, "not_found", "agent bridge binary not hosted on this server")
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			writeJSONError(w, http.StatusNotFound, "not_found", "agent bridge binary not hosted on this server")
			return
		}

		downloadName := componentPrefix
		if osName == "windows" {
			downloadName += ".exe"
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, downloadName))
		http.ServeContent(w, r, downloadName, info.ModTime(), f)
	}
}

func resolveAgentBridgeBinaryComponent(r *http.Request) (string, error) {
	if r.URL.RawQuery == "" {
		return agentBridgeBinaryFileNamePrefix, nil
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", errors.New("invalid query string")
	}
	rawVals, exists := q["component"]
	if !exists {
		return agentBridgeBinaryFileNamePrefix, nil
	}
	if len(rawVals) != 1 {
		return "", errors.New("component must be bridge or mcp")
	}
	switch rawVals[0] {
	case "bridge":
		return agentBridgeBinaryFileNamePrefix, nil
	case "mcp":
		return agentBridgeMCPBinaryFileNamePrefix, nil
	default:
		return "", errors.New("component must be bridge or mcp")
	}
}

func scanHostedAgentBridgePlatforms(binDir string) []string {
	platforms := make([]string, 0)
	if strings.TrimSpace(binDir) == "" {
		return platforms
	}
	for _, p := range agentBridgeSupportedPlatforms {
		if _, ok := resolveHostedAgentBridgeBinary(binDir, p.osName, p.arch); ok {
			platforms = append(platforms, p.osName+"/"+p.arch)
		}
	}
	sort.Strings(platforms)
	return platforms
}

func resolveHostedAgentBridgeBinary(binDir, osName, arch string) (string, bool) {
	return resolveHostedAgentBridgeComponentBinary(binDir, agentBridgeBinaryFileNamePrefix, osName, arch)
}

func resolveHostedAgentBridgeComponentBinary(binDir, componentPrefix, osName, arch string) (string, bool) {
	if strings.TrimSpace(binDir) == "" {
		return "", false
	}
	if componentPrefix != agentBridgeBinaryFileNamePrefix && componentPrefix != agentBridgeMCPBinaryFileNamePrefix {
		return "", false
	}
	if _, ok := agentBridgeAllowedOS[osName]; !ok {
		return "", false
	}
	if _, ok := agentBridgeAllowedArch[arch]; !ok {
		return "", false
	}
	baseReal, err := filepath.EvalSymlinks(filepath.Clean(binDir))
	if err != nil {
		return "", false
	}
	baseInfo, err := os.Stat(baseReal)
	if err != nil || !baseInfo.IsDir() {
		return "", false
	}
	fileName := fmt.Sprintf("%s-%s-%s", componentPrefix, osName, arch)
	if osName == "windows" {
		fileName += ".exe"
	}
	candidate := filepath.Join(baseReal, fileName)
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(baseReal, resolved)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	return resolved, true
}

func resolveAndValidateBridgeOrigin(r *http.Request) (string, error) {
	if r.URL.RawQuery != "" {
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			return "", errors.New("invalid query string")
		}
		if rawVals, exists := q["origin"]; exists {
			if len(rawVals) != 1 || rawVals[0] == "" {
				return "", errors.New("origin parameter must be a single non-empty http(s)://host[:port] value")
			}
			return validateExactBridgeOrigin(rawVals[0])
		}
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https") {
		scheme = "https"
	}
	host := strings.TrimSpace(r.Host)
	if host == "" {
		return "", errors.New("origin query parameter or Host header is required")
	}
	return validateExactBridgeOrigin(scheme + "://" + host)
}

func validateExactBridgeOrigin(raw string) (string, error) {
	if raw == "" || len(raw) > 256 {
		return "", errors.New("origin must be a valid http(s)://host[:port] value")
	}
	// Restrict strictly to URI origin syntax characters so shell/PowerShell
	// metacharacters, whitespace, quotes, backticks, newlines, and paths can
	// never pass validation.
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		ok := (c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == ':' || c == '/' || c == '.' || c == '-' || c == '[' || c == ']'
		if !ok {
			return "", errors.New("origin contains forbidden characters")
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("origin must be a valid http(s)://host[:port] URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("origin scheme must be http or https")
	}
	if u.User != nil || u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return "", errors.New("origin must not include credentials, path, query, or fragment")
	}
	hostname := u.Hostname()
	if hostname == "" || len(hostname) > 253 {
		return "", errors.New("origin host is invalid")
	}
	var canonicalHost string
	if addr, err := netip.ParseAddr(hostname); err == nil {
		if addr.Zone() != "" {
			return "", errors.New("origin IP must not include zone identifier")
		}
		if addr.Is6() {
			canonicalHost = "[" + addr.String() + "]"
		} else {
			canonicalHost = addr.String()
		}
	} else {
		if !isValidASCIIHostname(hostname) {
			return "", errors.New("origin hostname must be valid ASCII")
		}
		canonicalHost = strings.ToLower(hostname)
	}

	port := u.Port()
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
			return "", errors.New("origin port must be between 1 and 65535")
		}
		canonicalHost += ":" + port
	}
	if raw != u.Scheme+"://"+u.Host {
		return "", errors.New("origin must match exact http(s)://host[:port] syntax")
	}
	return u.Scheme + "://" + canonicalHost, nil
}

func isValidASCIIHostname(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-'
			if !ok {
				return false
			}
		}
	}
	return true
}

func renderAgentBridgeShellInstaller(cfg AgentBridgeInstallConfig, origin string) string {
	return fmt.Sprintf(`#!/bin/sh
set -eu

VERSION='%s'
ORIGIN='%s'
GITHUB_RELEASE_BASE_URL='%s'
LISTEN_ADDR='%s'
PAIR_CODE="${CONTROLHUB_PAIR_CODE:-}"

while [ "$#" -gt 0 ]; do
  case "$1" in
    --pair-code)
      if [ "$#" -lt 2 ]; then
        echo "error: --pair-code requires a value" >&2
        exit 1
      fi
      PAIR_CODE="$2"
      shift 2
      ;;
    --pair-code=*)
      PAIR_CODE="${1#--pair-code=}"
      shift 1
      ;;
    *)
      echo "error: unknown argument: $1" >&2
      exit 1
      ;;
  esac
done

RAW_OS="$(uname -s)"
case "${RAW_OS}" in
  Darwin) OS="darwin" ;;
  Linux)  OS="linux" ;;
  *)
    echo "error: unsupported OS: ${RAW_OS} (expected Darwin or Linux)" >&2
    exit 1
    ;;
esac

RAW_ARCH="$(uname -m)"
case "${RAW_ARCH}" in
  arm64|aarch64) ARCH="arm64" ;;
  x86_64|amd64)  ARCH="amd64" ;;
  *)
    echo "error: unsupported architecture: ${RAW_ARCH} (expected arm64 or amd64)" >&2
    exit 1
    ;;
esac

if ! command -v curl >/dev/null 2>&1; then
  echo "error: curl is required to install controlhub-agent-bridge" >&2
  exit 1
fi

INSTALL_DIR="${HOME}/.local/bin"
STATE_DIR="${HOME}/.config/controlhub-agent-bridge"
BIN_PATH="${INSTALL_DIR}/controlhub-agent-bridge"
MCP_PATH="${INSTALL_DIR}/controlhub-mcp"

mkdir -p "${INSTALL_DIR}" "${STATE_DIR}"
chmod 700 "${STATE_DIR}"

TMP_DIR="$(mktemp -d)"
cleanup() {
  rm -rf "${TMP_DIR}"
}
trap cleanup EXIT INT TERM

DIRECT_URL="${ORIGIN}/agent-bridge/binary/${OS}/${ARCH}"
MCP_DIRECT_URL="${ORIGIN}/agent-bridge/binary/${OS}/${ARCH}?component=mcp"
ARCHIVE_URL="${GITHUB_RELEASE_BASE_URL}/${VERSION}/controlhub_${VERSION}_${OS}_${ARCH}.tar.gz"
ARCHIVE_DIR="${TMP_DIR}/archive"
STAGED_BIN="${TMP_DIR}/controlhub-agent-bridge"
STAGED_MCP="${TMP_DIR}/controlhub-mcp"
PART_BIN="${TMP_DIR}/controlhub-agent-bridge.part"
PART_MCP="${TMP_DIR}/controlhub-mcp.part"
PART_ARCHIVE="${TMP_DIR}/bundle.tar.gz.part"
STAGED_ARCHIVE="${TMP_DIR}/bundle.tar.gz"

download_to_staged() {
  dl_url="$1"
  dl_part="$2"
  dl_dst="$3"
  rm -f "${dl_part}" "${dl_dst}"
  if curl -fsSL "${dl_url}" -o "${dl_part}" 2>/dev/null && [ -f "${dl_part}" ] && [ -s "${dl_part}" ]; then
    mv "${dl_part}" "${dl_dst}"
    return 0
  fi
  rm -f "${dl_part}" "${dl_dst}"
  return 1
}

echo "Installing controlhub-agent-bridge and controlhub-mcp (${VERSION}, ${OS}/${ARCH}) for ${ORIGIN}..."
if download_to_staged "${DIRECT_URL}" "${PART_BIN}" "${STAGED_BIN}"; then
  echo "Downloaded controlhub-agent-bridge from ControlHub server (${DIRECT_URL})."
  if download_to_staged "${MCP_DIRECT_URL}" "${PART_MCP}" "${STAGED_MCP}"; then
    echo "Downloaded controlhub-mcp from ControlHub server (${MCP_DIRECT_URL})."
  else
    echo "Server MCP binary not hosted; trying release archive ${ARCHIVE_URL} for controlhub-mcp..."
    mkdir -p "${ARCHIVE_DIR}"
    if ! download_to_staged "${ARCHIVE_URL}" "${PART_ARCHIVE}" "${STAGED_ARCHIVE}"; then
      echo "error: failed to download controlhub-mcp from server (${MCP_DIRECT_URL}) or release archive (${ARCHIVE_URL})" >&2
      exit 1
    fi
    if ! tar -xzf "${STAGED_ARCHIVE}" -C "${ARCHIVE_DIR}"; then
      echo "error: failed to extract controlhub-mcp from release archive (${ARCHIVE_URL})" >&2
      exit 1
    fi
    if [ ! -f "${ARCHIVE_DIR}/controlhub-mcp" ] || [ ! -s "${ARCHIVE_DIR}/controlhub-mcp" ]; then
      echo "error: controlhub-mcp not found or empty inside release archive" >&2
      exit 1
    fi
    mv "${ARCHIVE_DIR}/controlhub-mcp" "${STAGED_MCP}"
  fi
else
  echo "Server binary not hosted; downloading release archive from ${ARCHIVE_URL}..."
  mkdir -p "${ARCHIVE_DIR}"
  if ! download_to_staged "${ARCHIVE_URL}" "${PART_ARCHIVE}" "${STAGED_ARCHIVE}"; then
    echo "error: failed to download release archive from ${ARCHIVE_URL}" >&2
    exit 1
  fi
  if ! tar -xzf "${STAGED_ARCHIVE}" -C "${ARCHIVE_DIR}"; then
    echo "error: failed to extract release archive from ${ARCHIVE_URL}" >&2
    exit 1
  fi
  if [ ! -f "${ARCHIVE_DIR}/controlhub-agent-bridge" ] || [ ! -s "${ARCHIVE_DIR}/controlhub-agent-bridge" ]; then
    echo "error: controlhub-agent-bridge not found or empty inside release archive" >&2
    exit 1
  fi
  if [ ! -f "${ARCHIVE_DIR}/controlhub-mcp" ] || [ ! -s "${ARCHIVE_DIR}/controlhub-mcp" ]; then
    echo "error: controlhub-mcp not found or empty inside release archive" >&2
    exit 1
  fi
  mv "${ARCHIVE_DIR}/controlhub-agent-bridge" "${STAGED_BIN}"
  mv "${ARCHIVE_DIR}/controlhub-mcp" "${STAGED_MCP}"
fi

if [ ! -f "${STAGED_BIN}" ] || [ ! -s "${STAGED_BIN}" ] || [ ! -f "${STAGED_MCP}" ] || [ ! -s "${STAGED_MCP}" ]; then
  echo "error: both controlhub-agent-bridge and controlhub-mcp executables must be present and non-empty before installation" >&2
  exit 1
fi

chmod 755 "${STAGED_BIN}" "${STAGED_MCP}"
mv -f "${STAGED_BIN}" "${BIN_PATH}"
mv -f "${STAGED_MCP}" "${MCP_PATH}"
chmod 755 "${BIN_PATH}" "${MCP_PATH}"

if [ "${OS}" = "darwin" ] && command -v xattr >/dev/null 2>&1; then
  xattr -d com.apple.quarantine "${BIN_PATH}" 2>/dev/null || true
  xattr -d com.apple.quarantine "${MCP_PATH}" 2>/dev/null || true
fi

PAIR_FILE=""
if [ -n "${PAIR_CODE}" ]; then
  PAIR_FILE="${STATE_DIR}/bootstrap-pairing-code"
  (
    umask 077
    printf '%%s\n' "${PAIR_CODE}" > "${PAIR_FILE}"
  )
  chmod 600 "${PAIR_FILE}"
fi

build_service_path() {
  clean_path="$(printf '%%s' "${PATH:-}" | tr '\r\n' '::')"
  raw_path="${clean_path}:${HOME}/.local/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
  out=""
  old_ifs="${IFS}"
  IFS=':'
  set -f
  for entry in ${raw_path}; do
    [ -n "${entry}" ] || continue
    case "${entry}" in
      /*) ;;
      *) continue ;;
    esac
    case ":${out}:" in
      *":${entry}:"*) continue ;;
    esac
    if [ -z "${out}" ]; then
      out="${entry}"
    else
      out="${out}:${entry}"
    fi
  done
  set +f
  IFS="${old_ifs}"
  printf '%%s' "${out}"
}

xml_escape() {
  printf '%%s' "$1" | sed -e 's/&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g' -e 's/"/\&quot;/g' -e "s/'/\&apos;/g"
}

systemd_escape() {
  printf '%%s' "$1" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g' -e 's/%%/%%%%/g'
}

print_adapter_status() {
  health_json="$1"
  [ -n "${health_json}" ] || return 0
  if command -v python3 >/dev/null 2>&1; then
    printf '%%s' "${health_json}" | python3 -c '
import json, sys
try:
    data = json.load(sys.stdin)
except Exception:
    sys.exit(0)
adapters = data.get("adapters") or []
if not adapters:
    sys.exit(0)
print("Detected adapters:")
avail_count = 0
for ad in adapters:
    aid = ad.get("id") or ad.get("displayName") or "unknown"
    if ad.get("available"):
        avail_count += 1
        ver = ad.get("cliVersion") or ""
        suffix = f" ({ver})" if ver else ""
        print(f"  - {aid}: available{suffix}")
    else:
        reason = ad.get("unavailableReason") or "not found in daemon PATH"
        print(f"  - {aid}: unavailable ({reason})")
if avail_count == 0:
    print("Note: no local agent CLIs detected yet. Install codex or pi and click Rescan in ControlHub.")
' 2>/dev/null && return 0
  fi
  if printf '%%s' "${health_json}" | grep -q '"available":true'; then
    echo "Detected adapters: at least one local agent CLI is available (see ${HEALTH_URL})."
  else
    echo "Note: no local agent CLIs detected yet. Install codex or pi and click Rescan in ControlHub."
  fi
}

SERVICE_PATH="$(build_service_path)"

if [ "${OS}" = "darwin" ]; then
  LAUNCH_AGENTS_DIR="${HOME}/Library/LaunchAgents"
  LOGS_DIR="${HOME}/Library/Logs"
  PLIST_PATH="${LAUNCH_AGENTS_DIR}/dev.controlhub.agent-bridge.plist"
  ESCAPED_SERVICE_PATH="$(xml_escape "${SERVICE_PATH}")"
  mkdir -p "${LAUNCH_AGENTS_DIR}" "${LOGS_DIR}"
  {
    cat <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>dev.controlhub.agent-bridge</string>
  <key>EnvironmentVariables</key>
  <dict>
    <key>PATH</key>
    <string>${ESCAPED_SERVICE_PATH}</string>
  </dict>
  <key>ProgramArguments</key>
  <array>
    <string>${BIN_PATH}</string>
    <string>--listen</string>
    <string>${LISTEN_ADDR}</string>
    <string>--allow-origin</string>
    <string>${ORIGIN}</string>
    <string>--persistent-pairing</string>
EOF
    if [ -x "${MCP_PATH}" ]; then
      cat <<EOF
    <string>--mcp-bin</string>
    <string>${MCP_PATH}</string>
EOF
    fi
    if [ -n "${PAIR_FILE}" ]; then
      cat <<EOF
    <string>--bootstrap-pairing-code-file</string>
    <string>${PAIR_FILE}</string>
EOF
    fi
    cat <<EOF
  </array>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>StandardOutPath</key>
  <string>${LOGS_DIR}/controlhub-agent-bridge.log</string>
  <key>StandardErrorPath</key>
  <string>${LOGS_DIR}/controlhub-agent-bridge.log</string>
</dict>
</plist>
EOF
  } > "${PLIST_PATH}"

  UID_NUM="$(id -u)"
  launchctl bootout "gui/${UID_NUM}/dev.controlhub.agent-bridge" 2>/dev/null || true
  if ! launchctl bootstrap "gui/${UID_NUM}" "${PLIST_PATH}" 2>/dev/null; then
    launchctl unload "${PLIST_PATH}" 2>/dev/null || true
    launchctl load -w "${PLIST_PATH}"
  fi
else
  if command -v systemctl >/dev/null 2>&1 && systemctl --user show-environment >/dev/null 2>&1; then
    SYSTEMD_DIR="${HOME}/.config/systemd/user"
    UNIT_PATH="${SYSTEMD_DIR}/controlhub-agent-bridge.service"
    SYSTEMD_SERVICE_PATH="$(systemd_escape "${SERVICE_PATH}")"
    mkdir -p "${SYSTEMD_DIR}"
    EXEC_ARGS="--listen ${LISTEN_ADDR} --allow-origin ${ORIGIN} --persistent-pairing"
    if [ -x "${MCP_PATH}" ]; then
      EXEC_ARGS="${EXEC_ARGS} --mcp-bin ${MCP_PATH}"
    fi
    if [ -n "${PAIR_FILE}" ]; then
      EXEC_ARGS="${EXEC_ARGS} --bootstrap-pairing-code-file ${PAIR_FILE}"
    fi
    cat <<EOF > "${UNIT_PATH}"
[Unit]
Description=ControlHub Local Agent Bridge
After=network-online.target

[Service]
Type=simple
Environment="PATH=${SYSTEMD_SERVICE_PATH}"
ExecStart=${BIN_PATH} ${EXEC_ARGS}
Restart=on-failure
RestartSec=3

[Install]
WantedBy=default.target
EOF
    systemctl --user daemon-reload
    systemctl --user enable controlhub-agent-bridge.service
    systemctl --user restart controlhub-agent-bridge.service
  else
    PID_FILE="${STATE_DIR}/bridge.pid"
    if [ -f "${PID_FILE}" ]; then
      OLD_PID="$(cat "${PID_FILE}" 2>/dev/null || true)"
      if [ -n "${OLD_PID}" ]; then
        kill "${OLD_PID}" 2>/dev/null || true
      fi
    fi
    set -- --listen "${LISTEN_ADDR}" --allow-origin "${ORIGIN}" --persistent-pairing
    if [ -x "${MCP_PATH}" ]; then
      set -- "$@" --mcp-bin "${MCP_PATH}"
    fi
    if [ -n "${PAIR_FILE}" ]; then
      set -- "$@" --bootstrap-pairing-code-file "${PAIR_FILE}"
    fi
    PATH="${SERVICE_PATH}" nohup "${BIN_PATH}" "$@" >"${STATE_DIR}/bridge.log" 2>&1 </dev/null &
    echo "$!" > "${PID_FILE}"
  fi
fi

HEALTH_URL="http://${LISTEN_ADDR}/v1/health"
HEALTH_JSON=""
READY=0
ATTEMPT=0
while [ "${ATTEMPT}" -lt 8 ]; do
  if HEALTH_JSON="$(curl -fsS "${HEALTH_URL}" 2>/dev/null)"; then
    READY=1
    break
  fi
  ATTEMPT=$((ATTEMPT + 1))
  sleep 1
done

if [ "${READY}" -eq 1 ]; then
  echo "ControlHub Agent Bridge is running and healthy at ${HEALTH_URL} (origin: ${ORIGIN})."
  echo "Binary installed at ${BIN_PATH}"
  if [ -x "${MCP_PATH}" ]; then
    echo "MCP binary installed at ${MCP_PATH}"
  fi
  print_adapter_status "${HEALTH_JSON}"
else
  echo "warning: bridge daemon started but ${HEALTH_URL} did not respond within 8s; check logs." >&2
  exit 1
fi
`, cfg.Version, origin, cfg.GitHubReleaseBaseURL, cfg.DefaultListenAddr)
}

func renderAgentBridgePowerShellInstaller(cfg AgentBridgeInstallConfig, origin string) string {
	return fmt.Sprintf(`param(
  [string]$PairCode = $env:CONTROLHUB_PAIR_CODE
)

$ErrorActionPreference = "Stop"

$Version = '%s'
$Origin = '%s'
$GitHubReleaseBaseUrl = '%s'
$ListenAddr = '%s'

$ArchRaw = $env:PROCESSOR_ARCHITECTURE
if ($ArchRaw -eq "ARM64") {
  $Arch = "arm64"
} else {
  $Arch = "amd64"
}

$InstallDir = Join-Path $env:LOCALAPPDATA "ControlHub\bin"
$StateDir = Join-Path $env:LOCALAPPDATA "ControlHub\agent-bridge"
$BinPath = Join-Path $InstallDir "controlhub-agent-bridge.exe"
$McpPath = Join-Path $InstallDir "controlhub-mcp.exe"

New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
New-Item -ItemType Directory -Force -Path $StateDir | Out-Null

$TmpDir = Join-Path ([System.IO.Path]::GetTempPath()) ("controlhub-bridge-" + [System.Guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Force -Path $TmpDir | Out-Null

function Invoke-DownloadToStaged {
  param(
    [string]$Uri,
    [string]$PartPath,
    [string]$DestPath
  )
  Remove-Item -Force -Path $PartPath, $DestPath -ErrorAction SilentlyContinue
  try {
    Invoke-WebRequest -UseBasicParsing -Uri $Uri -OutFile $PartPath
    if ((Test-Path -Path $PartPath -PathType Leaf) -and ((Get-Item -Path $PartPath).Length -gt 0)) {
      Move-Item -Force -Path $PartPath -Destination $DestPath
      return $true
    }
  } catch {
    # Caller handles fallback or fatal error.
  }
  Remove-Item -Force -Path $PartPath, $DestPath -ErrorAction SilentlyContinue
  return $false
}

function Quote-WinArg {
  param([string]$Value)
  return '"' + ($Value -replace '(\\*)"', '$1$1\"' -replace '(\\+)$', '$1$1') + '"'
}

try {
  $DirectUrl = "$Origin/agent-bridge/binary/windows/$Arch"
  $McpDirectUrl = "$Origin/agent-bridge/binary/windows/${Arch}?component=mcp"
  $ArchiveUrl = "$GitHubReleaseBaseUrl/$Version/controlhub-agent-bridge_${Version}_windows_${Arch}.zip"
  $TmpBin = Join-Path $TmpDir "controlhub-agent-bridge.exe"
  $TmpMcp = Join-Path $TmpDir "controlhub-mcp.exe"
  $PartBin = Join-Path $TmpDir "controlhub-agent-bridge.exe.part"
  $PartMcp = Join-Path $TmpDir "controlhub-mcp.exe.part"
  $PartArchive = Join-Path $TmpDir "bundle.zip.part"
  $ArchivePath = Join-Path $TmpDir "bundle.zip"
  $ArchiveDir = Join-Path $TmpDir "archive"

  Write-Host "Installing controlhub-agent-bridge and controlhub-mcp ($Version, windows/$Arch) for $Origin..."
  if (Invoke-DownloadToStaged -Uri $DirectUrl -PartPath $PartBin -DestPath $TmpBin) {
    Write-Host "Downloaded controlhub-agent-bridge from ControlHub server ($DirectUrl)."
    if (Invoke-DownloadToStaged -Uri $McpDirectUrl -PartPath $PartMcp -DestPath $TmpMcp) {
      Write-Host "Downloaded controlhub-mcp from ControlHub server ($McpDirectUrl)."
    } else {
      Write-Host "Server MCP binary not hosted; trying release archive $ArchiveUrl for controlhub-mcp..."
      if (-not (Invoke-DownloadToStaged -Uri $ArchiveUrl -PartPath $PartArchive -DestPath $ArchivePath)) {
        throw "Failed to download controlhub-mcp.exe from server ($McpDirectUrl) or release archive ($ArchiveUrl)."
      }
      New-Item -ItemType Directory -Force -Path $ArchiveDir | Out-Null
      Expand-Archive -Path $ArchivePath -DestinationPath $ArchiveDir -Force
      $ExtractedMcp = Join-Path $ArchiveDir "controlhub-mcp.exe"
      if (-not ((Test-Path -Path $ExtractedMcp -PathType Leaf) -and ((Get-Item -Path $ExtractedMcp).Length -gt 0))) {
        throw "controlhub-mcp.exe not found or empty inside release archive"
      }
      Move-Item -Force -Path $ExtractedMcp -Destination $TmpMcp
    }
  } else {
    Write-Host "Server binary not hosted; downloading release archive from $ArchiveUrl..."
    if (-not (Invoke-DownloadToStaged -Uri $ArchiveUrl -PartPath $PartArchive -DestPath $ArchivePath)) {
      throw "Failed to download release archive from $ArchiveUrl."
    }
    New-Item -ItemType Directory -Force -Path $ArchiveDir | Out-Null
    Expand-Archive -Path $ArchivePath -DestinationPath $ArchiveDir -Force
    $ExtractedBin = Join-Path $ArchiveDir "controlhub-agent-bridge.exe"
    $ExtractedMcp = Join-Path $ArchiveDir "controlhub-mcp.exe"
    if (-not ((Test-Path -Path $ExtractedBin -PathType Leaf) -and ((Get-Item -Path $ExtractedBin).Length -gt 0))) {
      throw "controlhub-agent-bridge.exe not found or empty inside release archive"
    }
    if (-not ((Test-Path -Path $ExtractedMcp -PathType Leaf) -and ((Get-Item -Path $ExtractedMcp).Length -gt 0))) {
      throw "controlhub-mcp.exe not found or empty inside release archive"
    }
    Move-Item -Force -Path $ExtractedBin -Destination $TmpBin
    Move-Item -Force -Path $ExtractedMcp -Destination $TmpMcp
  }

  if (-not ((Test-Path -Path $TmpBin -PathType Leaf) -and ((Get-Item -Path $TmpBin).Length -gt 0) -and (Test-Path -Path $TmpMcp -PathType Leaf) -and ((Get-Item -Path $TmpMcp).Length -gt 0))) {
    throw "Both controlhub-agent-bridge.exe and controlhub-mcp.exe must be downloaded and non-empty before installation."
  }

  Get-Process -Name "controlhub-agent-bridge" -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue
  Move-Item -Force -Path $TmpBin -Destination $BinPath
  Move-Item -Force -Path $TmpMcp -Destination $McpPath

  $TaskArgs = "--listen $ListenAddr --allow-origin $Origin --persistent-pairing --mcp-bin " + (Quote-WinArg $McpPath)
  $LaunchArgs = $TaskArgs
  if ($PairCode -and $PairCode.Trim().Length -gt 0) {
    $PairFile = Join-Path $StateDir "bootstrap-pairing-code"
    Set-Content -Path $PairFile -Value $PairCode.Trim() -Encoding ascii -NoNewline
    $LaunchArgs = $TaskArgs + " --bootstrap-pairing-code-file " + (Quote-WinArg $PairFile)
  }

  Start-Process -FilePath $BinPath -ArgumentList $LaunchArgs -WindowStyle Hidden

  try {
    $Action = New-ScheduledTaskAction -Execute $BinPath -Argument $TaskArgs
    $Trigger = New-ScheduledTaskTrigger -AtLogOn
    Register-ScheduledTask -TaskName "ControlHubAgentBridge" -Action $Action -Trigger $Trigger -Force | Out-Null
  } catch {
    Write-Host "Note: could not register logon startup task automatically; bridge is running for this session."
  }

  $HealthUrl = "http://$ListenAddr/v1/health"
  $Ready = $false
  for ($i = 0; $i -lt 8; $i++) {
    try {
      $resp = Invoke-WebRequest -UseBasicParsing -Uri $HealthUrl -TimeoutSec 2
      if ($resp.StatusCode -eq 200) {
        $Ready = $true
        break
      }
    } catch {
      Start-Sleep -Seconds 1
    }
  }

  if ($Ready) {
    Write-Host "ControlHub Agent Bridge is running and healthy at $HealthUrl (origin: $Origin)."
    Write-Host "Binary installed at $BinPath"
    Write-Host "MCP binary installed at $McpPath"
  } else {
    throw "Bridge started but $HealthUrl did not respond within 8s."
  }
} finally {
  Remove-Item -Recurse -Force $TmpDir -ErrorAction SilentlyContinue
}
`, cfg.Version, origin, cfg.GitHubReleaseBaseURL, cfg.DefaultListenAddr)
}
