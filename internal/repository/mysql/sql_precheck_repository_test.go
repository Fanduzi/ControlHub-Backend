package mysql

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/sqllint"
)

func TestPrepareAndResolveStoredPrecheckEngine_TiDBDurableMarker(t *testing.T) {
	// 1. Static TiDB (no target / nil impact) stores mysql + {"declaredEngine":"tidb"},
	//    round-trips as engine="tidb" with Impact=nil and zero internal keys on wire JSON.
	storedEng, storedImpact, err := preparePrecheckStorage(sqllint.EngineTiDB, nil)
	if err != nil {
		t.Fatalf("preparePrecheckStorage static tidb: %v", err)
	}
	if storedEng != sqllint.EngineMySQL {
		t.Fatalf("storedEng = %q, want mysql", storedEng)
	}
	impactStr, ok := storedImpact.(string)
	if !ok || !strings.Contains(impactStr, `"declaredEngine":"tidb"`) {
		t.Fatalf("expected declaredEngine marker in impact_json, got %#v", storedImpact)
	}

	var p model.ChangeSQLPrecheck
	p.Engine = storedEng
	if err := populateChangeSQLPrecheck(&p, sql.Null[uint64]{}, sql.NullString{}, 0, 0, []byte("[]"), []byte(impactStr), "2026-12-23 12:00:00.000000"); err != nil {
		t.Fatalf("populateChangeSQLPrecheck static tidb: %v", err)
	}
	if p.Engine != sqllint.EngineTiDB {
		t.Fatalf("round-tripped static TiDB engine = %q, want tidb", p.Engine)
	}
	if p.Impact != nil {
		t.Fatalf("static TiDB precheck must keep wire Impact=nil, got %+v", p.Impact)
	}

	// 2. Live TiDB impact merges declaredEngine durably without leaking it onto wire JSON.
	liveImpactRaw, err := json.Marshal(model.SQLPrecheckImpact{
		TargetResourceID:      77,
		TargetEngine:          sqllint.EngineTiDB,
		TargetEnvironmentTier: model.EnvironmentTierStaging,
		DatabaseName:          "ledger_demo",
		Tables:                []model.TableImpactSummary{},
		Explains:              []model.StatementExplainImpact{},
	})
	if err != nil {
		t.Fatalf("marshal live impact: %v", err)
	}
	storedEng2, storedImpact2, err := preparePrecheckStorage(sqllint.EngineTiDB, liveImpactRaw)
	if err != nil {
		t.Fatalf("preparePrecheckStorage live tidb: %v", err)
	}
	if storedEng2 != sqllint.EngineMySQL {
		t.Fatalf("storedEng2 = %q, want mysql", storedEng2)
	}
	impactStr2 := storedImpact2.(string)
	if !strings.Contains(impactStr2, `"declaredEngine":"tidb"`) || !strings.Contains(impactStr2, `"targetResourceId":77`) {
		t.Fatalf("merged live TiDB impact missing expected fields: %s", impactStr2)
	}
	var pLive model.ChangeSQLPrecheck
	pLive.Engine = storedEng2
	if err := populateChangeSQLPrecheck(&pLive, sql.Null[uint64]{V: 77, Valid: true}, sql.NullString{String: "staging", Valid: true}, 0, 0, []byte("[]"), []byte(impactStr2), "2026-12-23 12:00:00.000000"); err != nil {
		t.Fatalf("populateChangeSQLPrecheck live tidb: %v", err)
	}
	if pLive.Engine != sqllint.EngineTiDB || pLive.Impact == nil || pLive.Impact.TargetResourceID != 77 {
		t.Fatalf("unexpected live TiDB decode: engine=%q impact=%+v", pLive.Engine, pLive.Impact)
	}
	wireBytes, err := json.Marshal(pLive)
	if err != nil {
		t.Fatalf("marshal wire precheck: %v", err)
	}
	if strings.Contains(string(wireBytes), "declaredEngine") {
		t.Fatalf("internal declaredEngine marker leaked onto wire JSON: %s", string(wireBytes))
	}

	// 3. Static MySQL and PostgreSQL keep impact_json=nil and preserve exact dialect.
	for _, eng := range []string{sqllint.EngineMySQL, sqllint.EnginePostgreSQL} {
		se, si, err := preparePrecheckStorage(eng, nil)
		if err != nil {
			t.Fatalf("preparePrecheckStorage(%s): %v", eng, err)
		}
		if se != eng || si != nil {
			t.Fatalf("preparePrecheckStorage(%s) = (%q, %#v), want (%q, nil)", eng, se, si, eng)
		}
		if got := resolveStoredPrecheckEngine(se, "", ""); got != eng {
			t.Fatalf("resolveStoredPrecheckEngine(%s) = %q, want %q", eng, got, eng)
		}
	}
}
