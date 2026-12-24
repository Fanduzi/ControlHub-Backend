package dbdiag

import (
	"strings"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func TestNormalizeCanonicalDDL_StripsVolatileNoiseAndPreservesColumnAutoIncrement(t *testing.T) {
	ddlV1 := "CREATE TABLE `orders` (\r\n" +
		"  `id` bigint unsigned NOT NULL AUTO_INCREMENT,   \r\n" +
		"  `status` varchar(32) NOT NULL,\r\n" +
		"  PRIMARY KEY (`id`)\r\n" +
		") ENGINE=InnoDB AUTO_INCREMENT=1042 AVG_ROW_LENGTH=512 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;   \r\n"

	ddlV1Later := "CREATE TABLE `orders` (\n" +
		"  `id` bigint unsigned NOT NULL AUTO_INCREMENT,\n" +
		"  `status` varchar(32) NOT NULL,\n" +
		"  PRIMARY KEY (`id`)\n" +
		") ENGINE=InnoDB AUTO_INCREMENT=998877 AVG_ROW_LENGTH=1024 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci\n"

	c1, h1, err := NormalizeCanonicalDDL(model.DBDiagEngineMySQL, ddlV1)
	if err != nil {
		t.Fatalf("NormalizeCanonicalDDL v1: %v", err)
	}
	c2, h2, err := NormalizeCanonicalDDL(model.DBDiagEngineMySQL, ddlV1Later)
	if err != nil {
		t.Fatalf("NormalizeCanonicalDDL v1Later: %v", err)
	}
	if h1 != h2 || c1 != c2 {
		t.Fatalf("expected identical canonical DDL and SHA-256 across AUTO_INCREMENT/AVG_ROW_LENGTH drift:\nc1=%q (%s)\nc2=%q (%s)", c1, h1, c2, h2)
	}
	if len(h1) != 64 {
		t.Fatalf("expected 64-char sha256 hex, got %d (%q)", len(h1), h1)
	}
	if !strings.Contains(c1, "`id` bigint unsigned NOT NULL AUTO_INCREMENT,") {
		t.Fatalf("column-level AUTO_INCREMENT must NOT be stripped: %s", c1)
	}
	if strings.Contains(c1, "AUTO_INCREMENT=") || strings.Contains(c1, "AVG_ROW_LENGTH=") {
		t.Fatalf("table-level volatile options must be stripped: %s", c1)
	}
	if strings.HasSuffix(c1, ";") {
		t.Fatalf("trailing semicolon should be stripped: %s", c1)
	}
}

func TestNormalizeCanonicalDDL_CapsOversizedDDLOnUTF8Boundary(t *testing.T) {
	big := "CREATE TABLE t (\n" + strings.Repeat("  c varchar(10) COMMENT '测试',\n", 20000) + ")"
	canon, sha, err := NormalizeCanonicalDDL(model.DBDiagEngineMySQL, big)
	if err != nil {
		t.Fatalf("NormalizeCanonicalDDL oversized: %v", err)
	}
	if len(canon) > model.MaxCanonicalDDLBytes {
		t.Fatalf("canonical length %d exceeds cap %d", len(canon), model.MaxCanonicalDDLBytes)
	}
	if !strings.HasSuffix(canon, "-- [truncated]") {
		t.Fatalf("expected truncation marker")
	}
	if len(sha) != 64 {
		t.Fatalf("expected 64-char sha256, got %d", len(sha))
	}
}

func TestComputeLineUnifiedDiff_IdenticalAndModified(t *testing.T) {
	v1 := strings.Join([]string{
		"CREATE TABLE `orders` (",
		"  `id` bigint unsigned NOT NULL AUTO_INCREMENT,",
		"  `status` varchar(32) NOT NULL,",
		"  `created_at` datetime(6) NOT NULL,",
		"  PRIMARY KEY (`id`)",
		") ENGINE=InnoDB DEFAULT CHARSET=utf8mb4",
	}, "\n")

	lines, added, removed := ComputeLineUnifiedDiff(v1, v1, 3)
	if len(lines) != 0 || added != 0 || removed != 0 {
		t.Fatalf("identical inputs must return empty diff: lines=%v added=%d removed=%d", lines, added, removed)
	}

	v2 := strings.Join([]string{
		"CREATE TABLE `orders` (",
		"  `id` bigint unsigned NOT NULL AUTO_INCREMENT,",
		"  `status` varchar(64) NOT NULL,",
		"  `discount_cents` bigint NOT NULL DEFAULT '0',",
		"  `created_at` datetime(6) NOT NULL,",
		"  PRIMARY KEY (`id`)",
		") ENGINE=InnoDB DEFAULT CHARSET=utf8mb4",
	}, "\n")

	lines, added, removed = ComputeLineUnifiedDiff(v1, v2, 1)
	if added != 2 || removed != 1 {
		t.Fatalf("want added=2 removed=1, got added=%d removed=%d lines=%+v", added, removed, lines)
	}
	foundAdded := false
	foundRemoved := false
	for _, l := range lines {
		if l.Kind == model.DBSchemaDiffLineAdded && strings.Contains(l.Line, "discount_cents") {
			foundAdded = true
		}
		if l.Kind == model.DBSchemaDiffLineRemoved && strings.Contains(l.Line, "varchar(32)") {
			foundRemoved = true
		}
	}
	if !foundAdded || !foundRemoved {
		t.Fatalf("expected discount_cents added and varchar(32) removed in diff: %+v", lines)
	}
}

func TestNormalizeCanonicalDDL_QuoteAwareTableComments(t *testing.T) {
	// P1 #08: AUTO_INCREMENT= inside COMMENT='...' MUST NOT be stripped, and whitespace
	// inside quoted comments must be preserved verbatim while outer AUTO_INCREMENT is stripped.
	ddl7 := "CREATE TABLE `orders` (\n  `id` bigint unsigned NOT NULL AUTO_INCREMENT,\n  PRIMARY KEY (`id`)\n) ENGINE=InnoDB AUTO_INCREMENT=99 COMMENT='AUTO_INCREMENT=7'"
	ddl8 := "CREATE TABLE `orders` (\n  `id` bigint unsigned NOT NULL AUTO_INCREMENT,\n  PRIMARY KEY (`id`)\n) ENGINE=InnoDB AUTO_INCREMENT=123 COMMENT='AUTO_INCREMENT=8'"
	ddl7Later := "CREATE TABLE `orders` (\n  `id` bigint unsigned NOT NULL AUTO_INCREMENT,\n  PRIMARY KEY (`id`)\n) ENGINE=InnoDB AUTO_INCREMENT=456 AVG_ROW_LENGTH=512 COMMENT='AUTO_INCREMENT=7';"

	c7, h7, err := NormalizeCanonicalDDL(model.DBDiagEngineMySQL, ddl7)
	if err != nil {
		t.Fatalf("normalize ddl7: %v", err)
	}
	c8, h8, err := NormalizeCanonicalDDL(model.DBDiagEngineMySQL, ddl8)
	if err != nil {
		t.Fatalf("normalize ddl8: %v", err)
	}
	c7Later, h7Later, err := NormalizeCanonicalDDL(model.DBDiagEngineMySQL, ddl7Later)
	if err != nil {
		t.Fatalf("normalize ddl7Later: %v", err)
	}

	if h7 == h8 || c7 == c8 {
		t.Fatalf("comment change AUTO_INCREMENT=7 vs =8 MUST produce distinct hashes:\nc7=%q (%s)\nc8=%q (%s)", c7, h7, c8, h8)
	}
	if !strings.Contains(c7, "COMMENT='AUTO_INCREMENT=7'") || !strings.Contains(c8, "COMMENT='AUTO_INCREMENT=8'") {
		t.Fatalf("quoted comments must be preserved verbatim:\nc7=%q\nc8=%q", c7, c8)
	}
	if h7 != h7Later || c7 != c7Later {
		t.Fatalf("outer AUTO_INCREMENT/AVG_ROW_LENGTH drift with same comment must match:\nc7=%q\nc7Later=%q", c7, c7Later)
	}
	diffLines, added, removed := ComputeLineUnifiedDiff(c7, c8, 1)
	if added != 1 || removed != 1 || len(diffLines) == 0 {
		t.Fatalf("expected +1/-1 diff for comment change, got +%d/-%d lines=%+v", added, removed, diffLines)
	}

	// Whitespace & escaped quotes inside COMMENT must survive while trailing escaped backslash ends the literal.
	ddlEsc1 := "CREATE TABLE `t` (\n  `id` int NOT NULL\n) ENGINE=InnoDB COMMENT='keep  two   spaces it\\'s AUTO_INCREMENT=7' AUTO_INCREMENT=88"
	ddlEsc2 := "CREATE TABLE `t` (\n  `id` int NOT NULL\n) ENGINE=InnoDB COMMENT='keep  two   spaces it\\'s AUTO_INCREMENT=7' AUTO_INCREMENT=99"
	ce1, he1, err := NormalizeCanonicalDDL(model.DBDiagEngineMySQL, ddlEsc1)
	if err != nil {
		t.Fatalf("normalize esc1: %v", err)
	}
	ce2, he2, err := NormalizeCanonicalDDL(model.DBDiagEngineMySQL, ddlEsc2)
	if err != nil {
		t.Fatalf("normalize esc2: %v", err)
	}
	if he1 != he2 || !strings.Contains(ce1, "COMMENT='keep  two   spaces it\\'s AUTO_INCREMENT=7'") || strings.Contains(ce1, "AUTO_INCREMENT=88") {
		t.Fatalf("escaped quote / whitespace normalization broken: ce1=%q ce2=%q", ce1, ce2)
	}

	// Doubled-quote escape ('') and trailing escaped backslash (\\')
	ddlSlash := "CREATE TABLE `t` (\n  `id` int NOT NULL\n) ENGINE=InnoDB COMMENT='end\\\\' AUTO_INCREMENT=77"
	cs, _, err := NormalizeCanonicalDDL(model.DBDiagEngineMySQL, ddlSlash)
	if err != nil {
		t.Fatalf("normalize slash: %v", err)
	}
	if !strings.Contains(cs, "COMMENT='end\\\\'") || strings.Contains(cs, "AUTO_INCREMENT=77") {
		t.Fatalf("escaped backslash closing quote failed: %q", cs)
	}
}
