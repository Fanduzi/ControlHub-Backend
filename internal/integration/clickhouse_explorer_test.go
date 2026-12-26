//go:build integration

package integration

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/fan/controlhub/internal/service"
)

func testCHExplorer(t *testing.T, h http.Handler, id uint64, token, other, generation string, db *sql.DB, switchToPartsReader func()) {
	t.Helper()
	countAudit := func(eventType, result string) int {
		t.Helper()
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM audit_events WHERE target_resource_id=? AND event_type=? AND result=?`, id, eventType, result).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// 1. Deep ClickHouse MergeTree schema endpoint: approved tables & approved columns ONLY.
	beforeSchemaAudit := countAudit("query.schema.clickhouse_schema.read", "success")
	rec := doBearer(t, h, http.MethodGet, fmt.Sprintf("/query-targets/%d/clickhouse/schema", id), token)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET clickhouse/schema = %d body=%s", rec.Code, rec.Body.String())
	}
	if countAudit("query.schema.clickhouse_schema.read", "success") != beforeSchemaAudit+1 {
		t.Fatal("clickhouse/schema did not write audit event")
	}
	var schema service.CHSchemaResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &schema); err != nil {
		t.Fatalf("decode clickhouse/schema: %v", err)
	}
	if schema.Generation != generation || schema.Database != "g2" || len(schema.Tables) == 0 {
		t.Fatalf("unexpected clickhouse/schema envelope: gen=%q db=%q tables=%d", schema.Generation, schema.Database, len(schema.Tables))
	}
	var foundEvents, foundLate, foundWide, foundMaskedParts bool
	for _, tbl := range schema.Tables {
		if tbl.Engine != "MergeTree" {
			t.Fatalf("table %s engine = %q, want MergeTree", tbl.Name, tbl.Engine)
		}
		switch tbl.Name {
		case "events":
			foundEvents = true
			if tbl.SortingKey != "observed_at" || tbl.TotalRows != 8 || tbl.TotalBytes == 0 || !tbl.Worksheet {
				t.Fatalf("unexpected events table metadata: %+v", tbl)
			}
			colByName := make(map[string]service.CHSchemaColumn, len(tbl.Columns))
			for _, col := range tbl.Columns {
				colByName[col.Name] = col
			}
			if _, leaked := colByName["missing_date"]; leaked {
				t.Fatal("events schema leaked column missing_date without disclosure policy")
			}
			if colByName["request_id"].Type != "UInt64" || colByName["request_id"].DisclosureMode != "raw_copy_allowed" {
				t.Fatalf("unexpected request_id column: %+v", colByName["request_id"])
			}
			if colByName["private_time"].DisclosureMode != "masked_no_copy" {
				t.Fatalf("unexpected private_time disclosure mode: %+v", colByName["private_time"])
			}
		case "late":
			foundLate = true
			if tbl.PartitionKey != "id" || tbl.SortingKey != "id" || tbl.TotalRows != 16 {
				t.Fatalf("unexpected late table metadata: %+v", tbl)
			}
		case "wide_unapproved_sort":
			foundWide = true
			// 36 DB-visible columns with only c01 approved must succeed under max_result_rows=32
			// AND suppress sortingKey/primaryKey because ORDER BY references unapproved c02.
			if len(tbl.Columns) != 1 || tbl.Columns[0].Name != "c01" {
				t.Fatalf("wide_unapproved_sort columns = %+v, want only [c01]", tbl.Columns)
			}
			if tbl.SortingKey != "" || tbl.PrimaryKey != "" {
				t.Fatalf("wide_unapproved_sort leaked unapproved sort/primary key: sort=%q primary=%q", tbl.SortingKey, tbl.PrimaryKey)
			}
		case "masked_parts":
			foundMaskedParts = true
			if tbl.PartitionKey != "region" {
				t.Fatalf("masked_parts partitionKey = %q, want region (approved column name)", tbl.PartitionKey)
			}
		}
	}
	if !foundEvents || !foundLate || !foundWide || !foundMaskedParts {
		t.Fatalf("missing expected tables in schema: events=%v late=%v wide=%v maskedParts=%v", foundEvents, foundLate, foundWide, foundMaskedParts)
	}
	tablesJSON, err := json.Marshal(schema.Tables)
	if err != nil {
		t.Fatalf("marshal schema.Tables: %v", err)
	}
	if strings.Contains(string(tablesJSON), "c02") {
		t.Fatalf("clickhouse/schema leaked unapproved column name c02: %s", string(tablesJSON))
	}

	// Unapproved actor is refused with 403 query_not_allowed.
	deniedSchema := doBearer(t, h, http.MethodGet, fmt.Sprintf("/query-targets/%d/clickhouse/schema", id), other)
	if deniedSchema.Code != http.StatusForbidden || !strings.Contains(deniedSchema.Body.String(), `"query_not_allowed"`) {
		t.Fatalf("other actor clickhouse/schema = %d %s, want 403 query_not_allowed", deniedSchema.Code, deniedSchema.Body.String())
	}

	// 2. Without GRANT SELECT ON system.parts (preview_reader), ClickHouse returns
	// 497 ACCESS_DENIED which MUST degrade gracefully to 200 partitionsAvailable=false!
	degradedRec := doBearer(t, h, http.MethodGet, fmt.Sprintf("/query-targets/%d/clickhouse/partitions?table=late&limit=50", id), token)
	if degradedRec.Code != http.StatusOK {
		t.Fatalf("GET clickhouse/partitions (no system.parts grant) = %d body=%s, want 200 degraded", degradedRec.Code, degradedRec.Body.String())
	}
	var degraded service.CHPartitionsResponse
	if err := json.Unmarshal(degradedRec.Body.Bytes(), &degraded); err != nil {
		t.Fatalf("decode degraded partitions: %v", err)
	}
	if degraded.PartitionsAvailable || len(degraded.Partitions) != 0 || degraded.Table != "late" || degraded.Database != "g2" {
		t.Fatalf("expected 497 graceful degradation partitionsAvailable=false, got %+v", degraded)
	}

	// 3. Switch to parts_reader (still under limited profile with max_result_rows=32 +
	// GRANT SELECT ON system.parts) and verify real active partitions + serverMaxResultRows clamping!
	switchToPartsReader()

	beforePartAudit := countAudit("query.schema.clickhouse_partitions.read", "success")
	partRec := doBearer(t, h, http.MethodGet, fmt.Sprintf("/query-targets/%d/clickhouse/partitions?table=late&limit=50", id), token)
	if partRec.Code != http.StatusOK {
		t.Fatalf("GET clickhouse/partitions(limit=50) = %d body=%s", partRec.Code, partRec.Body.String())
	}
	if countAudit("query.schema.clickhouse_partitions.read", "success") != beforePartAudit+1 {
		t.Fatal("clickhouse/partitions did not write audit event")
	}
	var parts service.CHPartitionsResponse
	if err := json.Unmarshal(partRec.Body.Bytes(), &parts); err != nil {
		t.Fatalf("decode clickhouse/partitions: %v", err)
	}
	if len(parts.Generation) != 64 || parts.Database != "g2" || parts.Table != "late" ||
		!parts.PartitionsAvailable || parts.Truncated || parts.TotalActiveParts != 16 || parts.TotalActiveRows != 16 || len(parts.Partitions) != 16 {
		t.Fatalf("unexpected late partitions response: %+v", parts)
	}
	// Non-DateTime partitioned table has epoch-zero min_time/max_time normalized to null.
	for _, p := range parts.Partitions {
		if p.MinTime != nil || p.MaxTime != nil {
			t.Fatalf("expected epoch-zero minTime/maxTime -> nil, got %+v", p)
		}
		if p.PartCount == 0 || p.Rows == 0 || p.BytesOnDisk == 0 {
			t.Fatalf("expected non-zero part stats: %+v", p)
		}
	}

	// 4. Smaller limit=5 reports exact truncated=true while preserving exact table totals.
	truncRec := doBearer(t, h, http.MethodGet, fmt.Sprintf("/query-targets/%d/clickhouse/partitions?table=late&limit=5", id), token)
	if truncRec.Code != http.StatusOK {
		t.Fatalf("GET clickhouse/partitions(limit=5) = %d body=%s", truncRec.Code, truncRec.Body.String())
	}
	var truncParts service.CHPartitionsResponse
	if err := json.Unmarshal(truncRec.Body.Bytes(), &truncParts); err != nil {
		t.Fatalf("decode truncated clickhouse/partitions: %v", err)
	}
	if !truncParts.PartitionsAvailable || !truncParts.Truncated || len(truncParts.Partitions) != 5 || truncParts.TotalActiveParts != 16 {
		t.Fatalf("unexpected truncated partitions response: %+v", truncParts)
	}

	// 5. Masked partition source (PARTITION BY region where region is masked_no_copy)
	// MUST suppress partition details fail-closed so masked partition values never leak.
	maskedRec := doBearer(t, h, http.MethodGet, fmt.Sprintf("/query-targets/%d/clickhouse/partitions?table=masked_parts&limit=30", id), token)
	if maskedRec.Code != http.StatusOK {
		t.Fatalf("GET clickhouse/partitions(masked_parts) = %d body=%s", maskedRec.Code, maskedRec.Body.String())
	}
	if strings.Contains(maskedRec.Body.String(), "secret-region") {
		t.Fatalf("clickhouse/partitions leaked masked partition value: %s", maskedRec.Body.String())
	}
	var maskedParts service.CHPartitionsResponse
	if err := json.Unmarshal(maskedRec.Body.Bytes(), &maskedParts); err != nil {
		t.Fatalf("decode masked_parts partitions: %v", err)
	}
	if maskedParts.PartitionsAvailable || len(maskedParts.Partitions) != 0 ||
		maskedParts.TotalActiveParts != 0 || maskedParts.TotalActiveRows != 0 || maskedParts.TotalActiveBytes != 0 {
		t.Fatalf("expected fail-closed suppression on masked_parts, got %+v", maskedParts)
	}

	// 6. Table with raw DateTime partition key alongside a masked temporal column
	// exposes partitions but keeps minTime/maxTime null.
	timedRec := doBearer(t, h, http.MethodGet, fmt.Sprintf("/query-targets/%d/clickhouse/partitions?table=timed_masked&limit=30", id), token)
	if timedRec.Code != http.StatusOK {
		t.Fatalf("GET clickhouse/partitions(timed_masked) = %d body=%s", timedRec.Code, timedRec.Body.String())
	}
	var timedParts service.CHPartitionsResponse
	if err := json.Unmarshal(timedRec.Body.Bytes(), &timedParts); err != nil {
		t.Fatalf("decode timed_masked partitions: %v", err)
	}
	if !timedParts.PartitionsAvailable || len(timedParts.Partitions) == 0 {
		t.Fatalf("expected available partitions on timed_masked, got %+v", timedParts)
	}
	for _, p := range timedParts.Partitions {
		if p.MinTime != nil || p.MaxTime != nil {
			t.Fatalf("expected nil minTime/maxTime when table has masked temporal column, got %+v", p)
		}
	}

	// 7. Table with >32 active partitions (40) under max_result_rows=32 clamps cleanly
	// without code 396 overflow, reports truncated=true, and preserves exact 40-part totals.
	manyRec := doBearer(t, h, http.MethodGet, fmt.Sprintf("/query-targets/%d/clickhouse/partitions?table=many_parts&limit=50", id), token)
	if manyRec.Code != http.StatusOK {
		t.Fatalf("GET clickhouse/partitions(many_parts, limit=50) = %d body=%s", manyRec.Code, manyRec.Body.String())
	}
	var manyParts service.CHPartitionsResponse
	if err := json.Unmarshal(manyRec.Body.Bytes(), &manyParts); err != nil {
		t.Fatalf("decode many_parts partitions: %v", err)
	}
	if !manyParts.PartitionsAvailable || !manyParts.Truncated || len(manyParts.Partitions) != 32 ||
		manyParts.TotalActiveParts != 40 || manyParts.TotalActiveRows != 40 {
		t.Fatalf("unexpected many_parts response under max_result_rows=32: %+v", manyParts)
	}

	// 8. Unapproved table returns 403 query_not_allowed.
	badTable := doBearer(t, h, http.MethodGet, fmt.Sprintf("/query-targets/%d/clickhouse/partitions?table=unapproved_secret_tbl", id), token)
	if badTable.Code != http.StatusForbidden || !strings.Contains(badTable.Body.String(), `"query_not_allowed"`) {
		t.Fatalf("unapproved table partitions = %d %s, want 403 query_not_allowed", badTable.Code, badTable.Body.String())
	}
}
