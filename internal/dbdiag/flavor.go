package dbdiag

import (
	"context"
	"database/sql"
	"strconv"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

// DetectMySQLFlavor queries read-only server version variables and optional
// Galera wsrep_on status to classify the exact MySQL/Percona/MariaDB/TiDB
// flavor without executing any write or privileged statement.
func DetectMySQLFlavor(ctx context.Context, db *sql.DB) (ServerInfo, error) {
	var version, comment sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT @@version, @@version_comment`).Scan(&version, &comment); err != nil {
		return ServerInfo{Flavor: model.DBDiagFlavorUnknown}, err
	}

	galeraActive := false
	var varName, varVal sql.NullString
	if err := db.QueryRowContext(ctx, `SHOW VARIABLES LIKE 'wsrep_on'`).Scan(&varName, &varVal); err == nil {
		v := strings.TrimSpace(varVal.String)
		if strings.EqualFold(v, "ON") || v == "1" {
			galeraActive = true
		}
	} else if err != sql.ErrNoRows && (ctx.Err() != nil || isMySQLTransportOrTimeoutError(err)) {
		return ServerInfo{Flavor: model.DBDiagFlavorUnknown}, err
	}

	return ClassifyMySQLFlavor(version.String, comment.String, galeraActive), nil
}

// ClassifyMySQLFlavor maps raw @@version, @@version_comment, and wsrep_on into
// a closed ServerFlavor and parsed major/minor/patch tuple.
func ClassifyMySQLFlavor(rawVersion, rawComment string, galeraActive bool) ServerInfo {
	ver := sanitizeBoundedText(rawVersion, maxVersionStringLen)
	comment := sanitizeBoundedText(rawComment, maxVersionStringLen)
	lowerVer := strings.ToLower(ver)
	lowerComment := strings.ToLower(comment)
	major, minor, patch := parseLeadingSemver(ver)

	info := ServerInfo{
		Flavor:         model.DBDiagFlavorUnknown,
		Version:        ver,
		VersionComment: comment,
		Major:          major,
		Minor:          minor,
		Patch:          patch,
		GaleraActive:   galeraActive,
	}

	switch {
	case strings.Contains(lowerVer, "tidb") || strings.Contains(lowerComment, "tidb"):
		info.Flavor = model.DBDiagFlavorTiDB
		if tmaj, tmin, tpat, ok := ParseTiDBSemver(ver); ok {
			info.Major, info.Minor, info.Patch = tmaj, tmin, tpat
		}
	case strings.Contains(lowerVer, "mariadb") || strings.Contains(lowerComment, "mariadb"):
		info.Flavor = model.DBDiagFlavorMariaDB
	case strings.Contains(lowerComment, "percona") || strings.Contains(lowerVer, "percona"):
		switch {
		case major == 5 && minor == 7:
			info.Flavor = model.DBDiagFlavorPercona57
		case major > 8 || (major == 8 && minor >= 4):
			info.Flavor = model.DBDiagFlavorPercona84
		case major == 8:
			info.Flavor = model.DBDiagFlavorPercona80
		}
	default:
		switch {
		case major == 5 && minor == 7:
			info.Flavor = model.DBDiagFlavorMySQL57
		case major > 8 || (major == 8 && minor >= 4):
			info.Flavor = model.DBDiagFlavorMySQL84
		case major == 8:
			info.Flavor = model.DBDiagFlavorMySQL80
		}
	}
	return info
}

// SupportsDataLocks reports whether the target exposes MySQL 8.0+
// performance_schema.data_locks / data_lock_waits instead of legacy
// information_schema.INNODB_LOCKS / INNODB_LOCK_WAITS.
func (s ServerInfo) SupportsDataLocks() bool {
	switch s.Flavor {
	case model.DBDiagFlavorMySQL80, model.DBDiagFlavorMySQL84,
		model.DBDiagFlavorPercona80, model.DBDiagFlavorPercona84:
		return true
	default:
		return false
	}
}

// SupportsReplicaStatusSyntax reports whether the target supports the modern
// SHOW REPLICA STATUS statement (MySQL/Percona >= 8.0.22 or MariaDB >= 10.5.1).
func (s ServerInfo) SupportsReplicaStatusSyntax() bool {
	switch s.Flavor {
	case model.DBDiagFlavorMariaDB:
		return versionAtLeast(s.Major, s.Minor, s.Patch, 10, 5, 1)
	case model.DBDiagFlavorMySQL84, model.DBDiagFlavorPercona84:
		return true
	case model.DBDiagFlavorMySQL80, model.DBDiagFlavorPercona80:
		return versionAtLeast(s.Major, s.Minor, s.Patch, 8, 0, 22)
	default:
		return false
	}
}

// SupportsShowAllReplicasStatus reports whether MariaDB multi-source
// SHOW ALL REPLICAS STATUS is available (MariaDB >= 10.5.1).
func (s ServerInfo) SupportsShowAllReplicasStatus() bool {
	return s.Flavor == model.DBDiagFlavorMariaDB && versionAtLeast(s.Major, s.Minor, s.Patch, 10, 5, 1)
}

// SupportsGroupReplication57 reports whether the server uses the MySQL 5.7
// replication_group_members schema (without MEMBER_ROLE or
// COUNT_TRANSACTIONS_REMOTE_APPLIED).
func (s ServerInfo) SupportsGroupReplication57() bool {
	return s.Flavor == model.DBDiagFlavorMySQL57 || s.Flavor == model.DBDiagFlavorPercona57
}

func versionAtLeast(maj, min, pat, wantMaj, wantMin, wantPat int) bool {
	if maj != wantMaj {
		return maj > wantMaj
	}
	if min != wantMin {
		return min > wantMin
	}
	return pat >= wantPat
}

func parseLeadingSemver(v string) (int, int, int) {
	// Extract the first dot-separated numeric triple (handles e.g. "8.0.40-31", "10.11.8-MariaDB", "8.0.11-TiDB-v8.1.0").
	start := strings.IndexAny(v, "0123456789")
	if start < 0 {
		return 0, 0, 0
	}
	rest := v[start:]
	end := 0
	for end < len(rest) {
		ch := rest[end]
		if (ch >= '0' && ch <= '9') || ch == '.' {
			end++
			continue
		}
		break
	}
	parts := strings.Split(rest[:end], ".")
	var nums [3]int
	for i := 0; i < len(parts) && i < 3; i++ {
		if n, err := strconv.Atoi(parts[i]); err == nil && n >= 0 {
			nums[i] = n
		}
	}
	return nums[0], nums[1], nums[2]
}

// ParseTiDBSemver extracts the TiDB release triple (e.g. 7.5.2 or 8.5.0) from a
// TiDB @@version string such as "8.0.11-TiDB-v8.5.0" or "5.7.25-TiDB-v7.5.2".
func ParseTiDBSemver(rawVersion string) (int, int, int, bool) {
	lower := strings.ToLower(rawVersion)
	idx := strings.Index(lower, "tidb")
	if idx < 0 {
		return 0, 0, 0, false
	}
	sub := rawVersion[idx+len("tidb"):]
	maj, min, pat := parseLeadingSemver(sub)
	if maj == 0 && min == 0 && pat == 0 {
		return 0, 0, 0, false
	}
	return maj, min, pat, true
}

func clampRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

func sanitizeBoundedText(s string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	trimmed := strings.TrimSpace(s)
	var b strings.Builder
	b.Grow(len(trimmed))
	runeCount := 0
	for _, r := range trimmed {
		if runeCount >= maxLen {
			break
		}
		if r < 0x20 || r == 0x7f {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
		runeCount++
	}
	return strings.TrimSpace(b.String())
}
