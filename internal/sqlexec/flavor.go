package sqlexec

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

// ServerIdentity holds parsed flavor and semantic version components for a
// target database server observed live at compile or dispatch time.
type ServerIdentity struct {
	Engine     string
	Flavor     string // mysql_57, mysql_80, mysql_84, percona_57/80/84, mariadb_106/1011/114/118, tidb, postgresql
	Major      int
	Minor      int
	Patch      int
	IsMariaDB  bool
	IsPercona  bool
	IsTiDB     bool
	RawVersion string
	RawComment string
}

var (
	semverRE     = regexp.MustCompile(`(\d+)\.(\d+)(?:\.(\d+))?`)
	tidbSemverRE = regexp.MustCompile(`(?i)tidb-v(\d+)\.(\d+)(?:\.(\d+))?`)
	nonIdentRE   = regexp.MustCompile(`[^a-z0-9_]+`)
)

// ParseServerIdentity parses VERSION() and optional @@version_comment into a
// canonical ServerIdentity for flavor-aware DDL/DML routing and gating.
func ParseServerIdentity(engine, version, versionComment string) ServerIdentity {
	normEngine := strings.ToLower(strings.TrimSpace(engine))
	verLower := strings.ToLower(strings.TrimSpace(version))
	commentLower := strings.ToLower(strings.TrimSpace(versionComment))

	id := ServerIdentity{
		Engine:     normEngine,
		RawVersion: sanitizeBoundedText(version, 128),
		RawComment: sanitizeBoundedText(versionComment, 128),
	}

	if normEngine == model.DBExecEnginePostgreSQL {
		id.Flavor = "postgresql"
		id.Major, id.Minor, id.Patch = parseSemverParts(verLower)
		return id
	}

	if strings.Contains(verLower, "tidb") || strings.Contains(commentLower, "tidb") || normEngine == model.DBExecEngineTiDB {
		id.Engine = model.DBExecEngineTiDB
		id.Flavor = "tidb"
		id.IsTiDB = true
		if m := tidbSemverRE.FindStringSubmatch(verLower); len(m) >= 3 {
			id.Major, _ = strconv.Atoi(m[1])
			id.Minor, _ = strconv.Atoi(m[2])
			if len(m) >= 4 && m[3] != "" {
				id.Patch, _ = strconv.Atoi(m[3])
			}
		} else {
			id.Major, id.Minor, id.Patch = parseSemverParts(verLower)
		}
		return id
	}

	id.Major, id.Minor, id.Patch = parseSemverParts(verLower)

	if strings.Contains(verLower, "mariadb") || strings.Contains(commentLower, "mariadb") {
		id.IsMariaDB = true
		switch {
		case id.Major == 10 && id.Minor == 6:
			id.Flavor = "mariadb_106"
		case id.Major == 10 && id.Minor == 11:
			id.Flavor = "mariadb_1011"
		case id.Major == 11 && id.Minor == 4:
			id.Flavor = "mariadb_114"
		case id.Major == 11 && id.Minor == 8:
			id.Flavor = "mariadb_118"
		default:
			if id.Major > 0 {
				id.Flavor = fmt.Sprintf("mariadb_%d%d", id.Major, id.Minor)
			} else {
				id.Flavor = "mariadb"
			}
		}
		return id
	}

	if strings.Contains(verLower, "percona") || strings.Contains(commentLower, "percona") {
		id.IsPercona = true
		switch {
		case id.Major == 5 && id.Minor == 7:
			id.Flavor = "percona_57"
		case id.Major == 8 && id.Minor == 0:
			id.Flavor = "percona_80"
		case id.Major == 8 && id.Minor == 4:
			id.Flavor = "percona_84"
		default:
			id.Flavor = "percona"
		}
		return id
	}

	switch {
	case id.Major == 5 && id.Minor == 7:
		id.Flavor = "mysql_57"
	case id.Major == 8 && id.Minor == 0:
		id.Flavor = "mysql_80"
	case id.Major == 8 && id.Minor == 4:
		id.Flavor = "mysql_84"
	default:
		id.Flavor = "mysql"
	}
	return id
}

// AtLeast reports whether the parsed version is >= (major, minor, patch).
func (s ServerIdentity) AtLeast(major, minor, patch int) bool {
	if s.Major != major {
		return s.Major > major
	}
	if s.Minor != minor {
		return s.Minor > minor
	}
	return s.Patch >= patch
}

// SupportsInnoDBRowVersionCounter reports whether the target exposes
// information_schema.INNODB_TABLES.TOTAL_ROW_VERSIONS (MySQL/Percona 8.0.29+ / 8.4+).
// MariaDB, TiDB, and MySQL/Percona 5.7 do NOT have this column.
func (s ServerIdentity) SupportsInnoDBRowVersionCounter() bool {
	if s.Engine == model.DBExecEnginePostgreSQL || s.IsMariaDB || s.IsTiDB {
		return false
	}
	return s.AtLeast(8, 0, 29)
}

// SupportsMySQLInstantDDL reports whether ALGORITHM=INSTANT is supported.
// MySQL/Percona 5.7 is unconditionally rejected; MySQL/Percona 8.0+ and MariaDB 10.6+ are allowed.
func (s ServerIdentity) SupportsMySQLInstantDDL() bool {
	if s.IsTiDB || s.Engine == model.DBExecEnginePostgreSQL {
		return false
	}
	if s.IsMariaDB {
		return s.AtLeast(10, 6, 0)
	}
	return s.AtLeast(8, 0, 0)
}

// UsesShowBinaryLogStatus reports whether the server prefers SHOW BINARY LOG STATUS
// over SHOW MASTER STATUS (MySQL/Percona 8.4+).
func (s ServerIdentity) UsesShowBinaryLogStatus() bool {
	return s.Engine != model.DBExecEnginePostgreSQL && !s.IsMariaDB && !s.IsTiDB && s.AtLeast(8, 4, 0)
}

func parseSemverParts(s string) (int, int, int) {
	m := semverRE.FindStringSubmatch(s)
	if len(m) < 3 {
		return 0, 0, 0
	}
	maj, _ := strconv.Atoi(m[1])
	min, _ := strconv.Atoi(m[2])
	var pat int
	if len(m) >= 4 && m[3] != "" {
		pat, _ = strconv.Atoi(m[3])
	}
	return maj, min, pat
}

// BuildPGRollbackTableName converts an execution key (e.g. "SQLEXEC-000042")
// into a strictly validated target-local rollback table identifier matching
// ^rb_[a-z0-9_]{1,60}$.
func BuildPGRollbackTableName(executionKey string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(executionKey))
	norm = nonIdentRE.ReplaceAllString(norm, "_")
	norm = strings.Trim(norm, "_")
	if norm == "" {
		return "", fmt.Errorf("execution key is empty")
	}
	name := "rb_" + norm
	if len(name) > 63 {
		name = name[:63]
	}
	if !model.IsValidPGRollbackTableName(name) {
		return "", fmt.Errorf("invalid rollback table identifier %q", name)
	}
	return name, nil
}
