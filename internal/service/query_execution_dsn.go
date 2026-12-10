package service

import (
	"errors"
	"net"
	"strconv"
	"strings"

	"github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
)

// clampProductionMaxRows applies the tighter production release cap before the
// guard applies its own default/hard-cap clamping. It is shared by Execute and
// ExecuteSavedStatement so the cap policy cannot drift.
func clampProductionMaxRows(environment string, requested int) int {
	if isProductionEnvironment(environment) && (requested == 0 || requested > productionHardMaxRows) {
		return productionHardMaxRows
	}
	return requested
}

// clampProductionMaxRowsForTarget applies the tighter production release cap
// using the target's canonical Environment.Tier single source of truth.
func clampProductionMaxRowsForTarget(target model.QueryTarget, requested int) int {
	if target.IsProductionEnvironment() && (requested == 0 || requested > productionHardMaxRows) {
		return productionHardMaxRows
	}
	return requested
}

// validateDSNBinding verifies the resolved DSN points at the selected target's
// host/port. Phase 37 must never run a query against a database other than the
// one the user selected; a credential misconfigured to another host/port is a
// fail-closed condition. The returned error never includes the DSN value.
func validateDSNBinding(dsn string, target model.QueryTarget) error {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return errDSNUnparseable
	}
	if !strings.EqualFold(strings.TrimSpace(cfg.Net), "tcp") {
		return errDSNNotTCP
	}
	// The go-sql-driver normalizes a portless tcp address to :3306 during
	// ParseDSN (ensureHavePort), which would silently bind a `tcp(host)` DSN to
	// host:3306. Phase 37 requires the credential to name an explicit port, so
	// inspect the raw address segment and fail closed when it omits one. The
	// credential DSNs are server-controlled env values, so locating the address
	// via the net prefix is safe here.
	rawAddr, ok := rawAddressFor(dsn, cfg.Net)
	if !ok {
		return errDSNAddressMalformed
	}
	if _, portStr, splitErr := net.SplitHostPort(rawAddr); splitErr != nil || portStr == "" {
		return errDSNPortMissing
	}
	host, portStr, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		return errDSNAddressMalformed
	}
	if !engineHostMatches(host, target.ConnectionContext.Host) {
		return errDSNHostMismatch
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return errDSNPortInvalid
	}
	if port != target.ConnectionContext.Port {
		return errDSNPortMismatch
	}
	return nil
}

// rawAddressFor extracts the address segment from a MySQL DSN's `net(addr)`
// authority. It returns ok=false when the DSN carries no explicit address.
func rawAddressFor(dsn, netName string) (string, bool) {
	prefix := netName + "("
	idx := strings.Index(dsn, prefix)
	if idx < 0 {
		return "", false
	}
	rest := dsn[idx+len(prefix):]
	end := strings.IndexByte(rest, ')')
	if end < 0 {
		return "", false
	}
	return rest[:end], true
}

// DSN-binding errors are fixed strings; they never echo the parsed DSN, which
// contains the credential password.
var (
	errDSNUnparseable      = errors.New("credential dsn is not parseable")
	errDSNNotTCP           = errors.New("credential dsn is not a tcp connection")
	errDSNAddressMalformed = errors.New("credential dsn address is not host:port")
	errDSNHostMismatch     = errors.New("credential dsn host does not match the target")
	errDSNPortMissing      = errors.New("credential dsn port is missing")
	errDSNPortInvalid      = errors.New("credential dsn port is not numeric")
	errDSNPortMismatch     = errors.New("credential dsn port does not match the target")
)

// engineHostMatches compares two host names case-insensitively after trimming.
func engineHostMatches(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// auditResultFor maps a history status to the audit_events.result vocabulary.
func auditResultFor(status model.QueryExecutionStatus) string {
	switch status {
	case model.QueryExecutionSuccess:
		return "success"
	case model.QueryExecutionTimeout:
		return "timeout"
	case model.QueryExecutionFailed:
		return "failed"
	case model.QueryExecutionCancelled:
		return "cancelled"
	default:
		return "validation_failed"
	}
}

func truncateString(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}
