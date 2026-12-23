// Package sqllint implements a deterministic, pure-Go SQL change linter and
// read-only EXPLAIN candidate extractor for MySQL/TiDB and PostgreSQL (ADR-1).
package sqllint

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	EngineMySQL      = "mysql"
	EngineTiDB       = "tidb"
	EnginePostgreSQL = "postgresql"

	MaxSQLPrecheckBytes      = 65536
	MaxSQLPrecheckStatements = 50
	MaxSQLPrecheckFindings   = 64
	MaxReferencedTables      = 16
)

func isMySQLDialect(engine string) bool {
	return engine == EngineMySQL || engine == EngineTiDB
}

// Closed severity enum ordered low < medium < high < critical.
const (
	SeverityLow      = "low"
	SeverityMedium   = "medium"
	SeverityHigh     = "high"
	SeverityCritical = "critical"
)

// Closed finding category enum.
const (
	CategorySecurity      = "security"
	CategoryDestructive   = "destructive"
	CategoryAvailability  = "availability"
	CategorySyntax        = "syntax"
	CategoryTransaction   = "transaction"
	CategoryCompatibility = "compatibility"
	CategoryPerformance   = "performance"
	CategorySchema        = "schema"
)

// Closed rule code catalog (ADR-1 / W1-P0-2).
const (
	RuleRCEFileExfil              = "RCE_FILE_EXFIL"
	RulePrivilegeEscalation       = "PRIVILEGE_ESCALATION"
	RuleDestructiveDropDatabase   = "DESTRUCTIVE_DROP_DATABASE"
	RuleDestructiveDropOrTruncate = "DESTRUCTIVE_DROP_OR_TRUNCATE"
	RuleDMLMissingWhere           = "DML_MISSING_WHERE"
	RuleDMLTautologyWhere         = "DML_TAUTOLOGY_WHERE"
	RuleDDLLockRisk               = "DDL_LOCK_RISK"
	RuleMySQLExecutableComment    = "MYSQL_EXECUTABLE_COMMENT"
	RuleDynamicSQLOrDoBlock       = "DYNAMIC_SQL_OR_DO_BLOCK"
	RuleSQLParseError             = "SQL_PARSE_ERROR"
	RuleMultiStatementDDLDMLMix   = "MULTI_STATEMENT_DDL_DML_MIX"
	RuleLiveImpactHighRows        = "LIVE_IMPACT_HIGH_ROWS"
	RuleMultiStatementScript      = "MULTI_STATEMENT_SCRIPT"
	RuleDDLDropColumnOrIndex      = "DDL_DROP_COLUMN_OR_INDEX"
	RuleDMLUnboundedBatch         = "DML_UNBOUNDED_BATCH"
	RuleLiveTargetTableMissing    = "LIVE_TARGET_TABLE_MISSING"
	RuleSelectStarOrMissingLimit  = "SELECT_STAR_OR_MISSING_LIMIT"
	RuleDDLRequirePrimaryKey      = "DDL_REQUIRE_PRIMARY_KEY"
	RuleDDLRequireTableComment    = "DDL_REQUIRE_TABLE_COMMENT"
	RuleDDLRequireColumnComment   = "DDL_REQUIRE_COLUMN_COMMENT"
	RuleDDLRequireUTF8MB4         = "DDL_REQUIRE_UTF8MB4"
	RuleDDLMaxIndexesPerTable     = "DDL_MAX_INDEXES_PER_TABLE"
	RuleDDLDisallowForeignKey     = "DDL_DISALLOW_FOREIGN_KEY"
)

// StatementKind categorizes a parsed statement for multi-statement mix analysis.
type StatementKind string

const (
	StatementKindDDL    StatementKind = "ddl"
	StatementKindDML    StatementKind = "dml"
	StatementKindSelect StatementKind = "select"
	StatementKindDCL    StatementKind = "dcl"
	StatementKindOther  StatementKind = "other"
)

// ExplainSkipReason records why Tier B live EXPLAIN is skipped for a statement.
const (
	ExplainSkipDDL           = "skipped_ddl"
	ExplainSkipUnfilteredDML = "skipped_unfiltered_dml"
	ExplainSkipUnsupported   = "skipped_unsupported"
	ExplainSkipForbiddenExpr = "skipped_forbidden_expr"
	ExplainSkipCap           = "skipped_cap"
)

// ErrInvalidInput indicates malformed lint parameters (bad engine, empty SQL, NUL bytes, or size/statement cap).
var ErrInvalidInput = errors.New("invalid sql lint input")

// Finding is one structured static or live-impact finding from the closed rule catalog.
type Finding struct {
	RuleCode       string `json:"ruleCode"`
	Severity       string `json:"severity"`
	Category       string `json:"category"`
	StatementIndex int    `json:"statementIndex"`
	Message        string `json:"message"`
	Suggestion     string `json:"suggestion,omitempty"`
}

// TableRef is one normalized referenced base table extracted from the SQL AST.
// StmtIndex, Mutating, and ExpectsExisting are internal metadata used by Tier A
// live impact evaluation so read-only SELECTs or CREATE TABLEs do not trigger
// false-positive large-table or missing-table findings.
type TableRef struct {
	Schema          string `json:"schema,omitempty"`
	Table           string `json:"table"`
	StmtIndex       int    `json:"-"`
	Mutating        bool   `json:"-"`
	ExpectsExisting bool   `json:"-"`
}

// ExplainCandidate holds an AST-synthesized read-only SELECT candidate for Tier B
// live EXPLAIN inspection. Candidates MUST still pass QueryGuard.GuardExplainSelect
// or pgsql.GuardPG before touching any target database.
type ExplainCandidate struct {
	StatementIndex       int    `json:"statementIndex"`
	Kind                 string `json:"kind"` // update | delete | insert_select | select | other
	SynthesizedSelectSQL string `json:"-"`    // never serialized to API responses
	SkipReason           string `json:"skipReason,omitempty"`
}

// StatementSummary captures per-statement classification and candidate metadata.
type StatementSummary struct {
	Index     int
	Kind      StatementKind
	Tables    []TableRef
	Candidate ExplainCandidate
}

// Result is the deterministic output of Lint(engine, sql).
type Result struct {
	Engine              string             `json:"engine"`
	SQLSHA256           string             `json:"sqlSha256"`
	StatementCount      int                `json:"statementCount"`
	RiskLevel           string             `json:"riskLevel"`
	HasCriticalFindings bool               `json:"hasCriticalFindings"`
	FindingsTruncated   bool               `json:"findingsTruncated"`
	Findings            []Finding          `json:"findings"`
	ReferencedTables    []TableRef         `json:"-"`
	Statements          []StatementSummary `json:"-"`
}

// SeverityRank maps severity strings to numeric rank (low=1 .. critical=4).
func SeverityRank(sev string) int {
	switch sev {
	case SeverityCritical:
		return 4
	case SeverityHigh:
		return 3
	case SeverityMedium:
		return 2
	default:
		return 1
	}
}

// NormalizeEngine validates and normalizes the SQL lint engine ("mysql" | "tidb" | "postgresql").
func NormalizeEngine(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case EngineMySQL:
		return EngineMySQL, nil
	case EngineTiDB:
		return EngineTiDB, nil
	case EnginePostgreSQL:
		return EnginePostgreSQL, nil
	default:
		return "", fmt.Errorf("%w: engine must be mysql, tidb, or postgresql", ErrInvalidInput)
	}
}

// Lint runs the deterministic two-pass SQL change linter without touching any database,
// using the built-in default policy (100% backward compatible with v1.13.1).
func Lint(rawEngine, sqlText string) (Result, error) {
	return LintWithPolicy(rawEngine, sqlText, DefaultEffectivePolicy())
}

// LintWithPolicy runs the deterministic two-pass SQL change linter with a resolved
// EffectivePolicy, enforcing locked rules, filtering disabled non-locked rules,
// remapping overridden severities, evaluating configurable thresholds, and recomputing
// RiskLevel and HasCriticalFindings.
func LintWithPolicy(rawEngine, sqlText string, policy EffectivePolicy) (Result, error) {
	engine, err := NormalizeEngine(rawEngine)
	if err != nil {
		return Result{}, err
	}
	if !utf8.ValidString(sqlText) {
		return Result{}, fmt.Errorf("%w: sql must be valid UTF-8", ErrInvalidInput)
	}
	if strings.ContainsRune(sqlText, '\x00') {
		return Result{}, fmt.Errorf("%w: sql must not contain NUL bytes", ErrInvalidInput)
	}
	if len(sqlText) > MaxSQLPrecheckBytes {
		return Result{}, fmt.Errorf("%w: sql exceeds maximum size of %d bytes", ErrInvalidInput, MaxSQLPrecheckBytes)
	}
	if strings.TrimSpace(sqlText) == "" {
		return Result{}, fmt.Errorf("%w: sql must not be empty", ErrInvalidInput)
	}

	sum := sha256.Sum256([]byte(sqlText))
	sqlSHA := hex.EncodeToString(sum[:])

	stmts, tail, lexErr := splitStatements(sqlText, engine)
	totalStmts := len(stmts)
	if lexErr != nil {
		totalStmts++
	}
	if totalStmts == 0 {
		return Result{}, fmt.Errorf("%w: sql contains no executable statements", ErrInvalidInput)
	}
	if totalStmts > MaxSQLPrecheckStatements {
		return Result{}, fmt.Errorf("%w: sql exceeds maximum of %d statements", ErrInvalidInput, MaxSQLPrecheckStatements)
	}

	var (
		allFindings   []Finding
		summaries     = make([]StatementSummary, 0, totalStmts)
		tableIdx      = make(map[string]int)
		createdTables = make(map[string]bool)
		tables        = make([]TableRef, 0)
		hasDDL        bool
		hasDML        bool
	)

	for i, st := range stmts {
		idx := i + 1
		if st.hasExecutableComment {
			allFindings = append(allFindings, Finding{
				RuleCode:       RuleMySQLExecutableComment,
				Severity:       SeverityHigh,
				Category:       CategorySecurity,
				StatementIndex: idx,
				Message:        "MySQL version-conditional executable comment (/*!...*/) detected and unpacked for inspection",
				Suggestion:     "Avoid MySQL executable comments in change scripts; write explicit SQL statements.",
			})
		}

		var (
			stFindings []Finding
			summary    StatementSummary
		)
		if isMySQLDialect(engine) {
			summary, stFindings = analyzeMySQLStatement(st.effectiveSQL, engine, idx, policy)
		} else {
			summary, stFindings = analyzePGStatement(st.effectiveSQL, idx, policy)
		}
		allFindings = append(allFindings, stFindings...)
		summaries = append(summaries, summary)

		switch summary.Kind {
		case StatementKindDDL:
			hasDDL = true
		case StatementKindDML:
			hasDML = true
		}
		for _, ref := range summary.Tables {
			if isSystemTableRef(engine, ref) || ref.Table == "" {
				continue
			}
			if ref.StmtIndex == 0 {
				ref.StmtIndex = idx
			}
			key := tableRefDedupKey(engine, ref)
			if !ref.ExpectsExisting {
				createdTables[key] = true
			}
			if existingIdx, seen := tableIdx[key]; seen {
				cur := &tables[existingIdx]
				if ref.Mutating && !cur.Mutating {
					cur.Mutating = true
					cur.StmtIndex = ref.StmtIndex
				} else if cur.StmtIndex == 0 {
					cur.StmtIndex = ref.StmtIndex
				}
				if ref.ExpectsExisting && !createdTables[key] {
					cur.ExpectsExisting = true
				}
				continue
			}
			if len(tables) < MaxReferencedTables {
				if createdTables[key] {
					ref.ExpectsExisting = false
				}
				tableIdx[key] = len(tables)
				tables = append(tables, ref)
			}
		}
	}

	if lexErr != nil {
		// Analyze the malformed tail fail-closed while preserving full AST findings
		// from every completed prefix statement so trailing syntax errors never
		// suppress critical findings in earlier statements.
		tailIdx := len(stmts) + 1
		if isMySQLDialect(engine) && containsExecutableComment(tail) {
			allFindings = append(allFindings, Finding{
				RuleCode:       RuleMySQLExecutableComment,
				Severity:       SeverityHigh,
				Category:       CategorySecurity,
				StatementIndex: tailIdx,
				Message:        "MySQL version-conditional executable comment (/*!...*/) detected",
				Suggestion:     "Write standard SQL directly instead of hiding statements inside executable comments.",
			})
		}
		allFindings = append(allFindings, scanFallbackTokens(tail, engine, tailIdx)...)
		allFindings = append(allFindings, Finding{
			RuleCode:       RuleSQLParseError,
			Severity:       SeverityHigh,
			Category:       CategorySyntax,
			StatementIndex: tailIdx,
			Message:        "SQL lexical analysis failed: " + lexErr.Error(),
			Suggestion:     "Fix unterminated quotes or comments and re-run precheck.",
		})
		summaries = append(summaries, StatementSummary{
			Index: tailIdx,
			Kind:  StatementKindOther,
			Candidate: ExplainCandidate{
				StatementIndex: tailIdx,
				Kind:           "other",
				SkipReason:     ExplainSkipUnsupported,
			},
		})
	}

	if hasDDL && hasDML {
		allFindings = append(allFindings, Finding{
			RuleCode:       RuleMultiStatementDDLDMLMix,
			Severity:       SeverityHigh,
			Category:       CategoryTransaction,
			StatementIndex: 0,
			Message:        "Multi-statement script mixes DDL and DML statements (DDL causes implicit commits in MySQL)",
			Suggestion:     "Separate schema DDL and data backfill DML into distinct change requests.",
		})
	} else if len(summaries) > 1 {
		allFindings = append(allFindings, Finding{
			RuleCode:       RuleMultiStatementScript,
			Severity:       SeverityMedium,
			Category:       CategoryTransaction,
			StatementIndex: 0,
			Message:        fmt.Sprintf("Script contains %d statements; review transactional atomicity and rollback order", len(summaries)),
			Suggestion:     "Verify idempotency and rollback plan for each statement in the batch.",
		})
	}

	findings, riskLevel, hasCritical, truncated := policy.ApplyFindings(allFindings)
	return Result{
		Engine:              engine,
		SQLSHA256:           sqlSHA,
		StatementCount:      len(summaries),
		RiskLevel:           riskLevel,
		HasCriticalFindings: hasCritical,
		FindingsTruncated:   truncated,
		Findings:            findings,
		ReferencedTables:    tables,
		Statements:          summaries,
	}, nil
}

// FinalizeFindings deduplicates findings, computes overall riskLevel and
// hasCriticalFindings BEFORE capping, sorts highest severity first so critical
// and high findings are never dropped by truncation, and caps at MaxSQLPrecheckFindings.
func FinalizeFindings(raw []Finding) (findings []Finding, riskLevel string, hasCritical bool, truncated bool) {
	if len(raw) == 0 {
		return []Finding{}, SeverityLow, false, false
	}
	seen := make(map[string]struct{}, len(raw))
	dedup := make([]Finding, 0, len(raw))
	maxRank := 1
	riskLevel = SeverityLow
	for _, f := range raw {
		key := fmt.Sprintf("%d|%s|%s", f.StatementIndex, f.RuleCode, f.Message)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		dedup = append(dedup, f)
		if r := SeverityRank(f.Severity); r > maxRank {
			maxRank = r
			riskLevel = f.Severity
		}
		if f.Severity == SeverityCritical {
			hasCritical = true
		}
	}
	slices.SortStableFunc(dedup, func(a, b Finding) int {
		if c := cmp.Compare(SeverityRank(b.Severity), SeverityRank(a.Severity)); c != 0 {
			return c
		}
		if c := cmp.Compare(a.StatementIndex, b.StatementIndex); c != 0 {
			return c
		}
		if c := cmp.Compare(a.RuleCode, b.RuleCode); c != 0 {
			return c
		}
		return cmp.Compare(a.Message, b.Message)
	})
	if len(dedup) > MaxSQLPrecheckFindings {
		dedup = dedup[:MaxSQLPrecheckFindings]
		truncated = true
	}
	return dedup, riskLevel, hasCritical, truncated
}

func tableRefDedupKey(engine string, ref TableRef) string {
	if engine == EnginePostgreSQL {
		// PostgreSQL parser already folds unquoted identifiers to lowercase while
		// preserving quoted identifier case (e.g. "Orders" vs orders).
		return ref.Schema + "\x00" + ref.Table
	}
	return strings.ToLower(ref.Schema) + "\x00" + strings.ToLower(ref.Table)
}

func isSystemTableRef(engine string, ref TableRef) bool {
	schema := strings.ToLower(strings.TrimSpace(ref.Schema))
	if schema == "" {
		return false
	}
	if isMySQLDialect(engine) {
		switch schema {
		case "mysql", "information_schema", "performance_schema", "sys":
			return true
		}
		return false
	}
	switch schema {
	case "pg_catalog", "information_schema", "pg_toast":
		return true
	}
	return strings.HasPrefix(schema, "pg_")
}
