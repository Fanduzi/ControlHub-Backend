package service

import (
	"fmt"
	"math"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/schemadiff"
)

const (
	bytesPerMiB = 1024.0 * 1024.0
	bytesPerGiB = 1024.0 * 1024.0 * 1024.0

	maxHealthFindings           = 80
	maxHealthHotOrColdTables    = 10
	maxCapacityRunwayDaysCapped = 365000
)

// DBDiagRuntimeStabilitySignals summarizes recent runtime health telemetry
// (replication lag, lock waits, deadlocks, overall status) from the latest
// diagnostic snapshot to inform the runtime_stability dimension.
type DBDiagRuntimeStabilitySignals struct {
	Available        bool
	Status           string
	ReplicationLagMs *int64
	BlockedSessions  *uint32
	MaxLockWaitMs    *uint64
	DeadlockDelta    *uint32
}

// ResolveHealthScoringPolicy applies the strict precedence hierarchy:
// exact engine:<engine> -> tier:<tier> -> default -> built-in defaults.
func ResolveHealthScoringPolicy(
	policies []model.DBHealthScoringPolicy,
	engine, envTier string,
) (scopeKey string, version uint64, weights model.DBHealthScoringWeights, thresholds model.DBHealthScoringThresholds) {
	byScope := make(map[string]model.DBHealthScoringPolicy, len(policies))
	for _, p := range policies {
		byScope[p.ScopeKey] = p
	}

	engKey := "engine:" + strings.ToLower(strings.TrimSpace(engine))
	if p, ok := byScope[engKey]; ok {
		return p.ScopeKey, p.Version, p.Weights, p.Thresholds
	}
	tierKey := "tier:" + strings.ToLower(strings.TrimSpace(envTier))
	if p, ok := byScope[tierKey]; ok {
		return p.ScopeKey, p.Version, p.Weights, p.Thresholds
	}
	if p, ok := byScope[model.DBHealthPolicyScopeDefault]; ok {
		return p.ScopeKey, p.Version, p.Weights, p.Thresholds
	}
	return model.DBHealthPolicyScopeDefault, 1, model.DefaultDBHealthScoringWeights(), model.DefaultDBHealthScoringThresholds()
}

// ComputeLinearRegressionCapacityForecast computes honest OLS storage growth
// slope (bytes/day) and days-until-threshold runway over chronologically sorted
// total-storage capture points.
//
// Invariants:
//   - estimatedDailyGrowthBytes is nil when < 2 samples or elapsed span < 1h.
//   - daysUntilThreshold is nil when growth <= 0, unknown, or already >= threshold.
func ComputeLinearRegressionCapacityForecast(
	points []model.DBHealthCapacityPoint,
	targetGiB float64,
) model.DBHealthCapacityForecast {
	if targetGiB <= 0 {
		targetGiB = model.DefaultDBHealthScoringThresholds().CapacityTargetGiB
	}
	thresholdBytes := uint64(math.Round(targetGiB * bytesPerGiB))

	sorted := append([]model.DBHealthCapacityPoint(nil), points...)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].CapturedAt.Before(sorted[j].CapturedAt)
	})

	out := model.DBHealthCapacityForecast{
		ThresholdBytes: thresholdBytes,
		SampleCount:    len(sorted),
		Series:         sorted,
	}
	if len(sorted) == 0 {
		out.Status = model.DBHealthCheckUnavailable
		reason := "No table size snapshots captured yet."
		out.Reason = &reason
		out.Series = []model.DBHealthCapacityPoint{}
		return out
	}

	latestTotal := sorted[len(sorted)-1].TotalBytes
	out.TotalStorageBytes = &latestTotal

	if len(sorted) < 2 {
		out.Status = model.DBHealthCheckPartial
		reason := "At least 2 size snapshots spanning >= 1 hour are required to project daily growth."
		out.Reason = &reason
		return out
	}

	span := sorted[len(sorted)-1].CapturedAt.Sub(sorted[0].CapturedAt)
	if span < time.Hour {
		out.Status = model.DBHealthCheckPartial
		reason := "Elapsed snapshot span is under 1 hour; collecting additional samples before projecting daily growth."
		out.Reason = &reason
		return out
	}

	t0 := sorted[0].CapturedAt
	n := float64(len(sorted))
	var sumX, sumY float64
	xs := make([]float64, len(sorted))
	ys := make([]float64, len(sorted))
	for i, pt := range sorted {
		x := pt.CapturedAt.Sub(t0).Hours() / 24.0
		y := float64(pt.TotalBytes)
		xs[i] = x
		ys[i] = y
		sumX += x
		sumY += y
	}
	meanX := sumX / n
	meanY := sumY / n
	var num, den float64
	for i := range sorted {
		dx := xs[i] - meanX
		num += dx * (ys[i] - meanY)
		den += dx * dx
	}
	if den <= 1e-12 {
		out.Status = model.DBHealthCheckPartial
		reason := "Insufficient timestamp separation to fit storage growth trend."
		out.Reason = &reason
		return out
	}

	slope := num / den
	dailyGrowth := int64(math.Round(slope))
	out.EstimatedDailyGrowthBytes = &dailyGrowth
	out.Status = model.DBHealthCheckAvailable

	if dailyGrowth > 0 && latestTotal < thresholdBytes {
		remaining := float64(thresholdBytes - latestTotal)
		daysFloat := math.Floor(remaining / float64(dailyGrowth))
		if daysFloat > maxCapacityRunwayDaysCapped {
			daysFloat = maxCapacityRunwayDaysCapped
		}
		if daysFloat < 0 {
			daysFloat = 0
		}
		days := uint32(daysFloat)
		out.DaysUntilThreshold = &days
	}
	return out
}

// ComputeSingleTableDailyGrowthBytes computes OLS daily storage growth in bytes/day
// over a single table's size series, returning nil when < 2 points or span < 1h.
func ComputeSingleTableDailyGrowthBytes(series []model.DBTableStoragePoint) *int64 {
	if len(series) < 2 {
		return nil
	}
	pts := make([]model.DBHealthCapacityPoint, len(series))
	for i, s := range series {
		pts[i] = model.DBHealthCapacityPoint{
			CapturedAt: s.CapturedAt,
			TotalBytes: s.DataBytes + s.IndexBytes,
			DataBytes:  s.DataBytes,
			IndexBytes: s.IndexBytes,
		}
	}
	fc := ComputeLinearRegressionCapacityForecast(pts, model.DefaultDBHealthScoringThresholds().CapacityTargetGiB)
	return fc.EstimatedDailyGrowthBytes
}

// ComputeWorkloadDiurnalProfile derives hot/cold table classifications and a
// 24-hour UTC diurnal curve from Phase 1's persisted db_table_workload_snapshots.
func ComputeWorkloadDiurnalProfile(
	resourceID uint64,
	rows []model.DBTableWorkloadSnapshotRow,
) model.DBHealthWorkloadProfile {
	out := model.DBHealthWorkloadProfile{
		Status:          model.DBHealthCheckUnavailable,
		HotTables:       []model.DBHealthWorkloadTableItem{},
		ColdTables:      []model.DBHealthWorkloadTableItem{},
		DiurnalUTCHours: []model.DBHealthDiurnalHourItem{},
	}
	if len(rows) == 0 {
		return out
	}

	type tblAgg struct {
		dbName string
		tbl    string
		writes uint64
		reads  uint64
	}
	byTable := make(map[string]*tblAgg)
	hours := make([]model.DBHealthDiurnalHourItem, 24)
	for h := 0; h < 24; h++ {
		hours[h] = model.DBHealthDiurnalHourItem{HourUTC: h}
	}
	hourSnapshots := make([]map[time.Time]struct{}, 24)
	for h := 0; h < 24; h++ {
		hourSnapshots[h] = make(map[time.Time]struct{})
	}

	measuredDeltaRows := 0
	for _, row := range rows {
		if row.CounterResetDetected {
			continue
		}
		if row.DeltaInsertRows == nil && row.DeltaUpdateRows == nil && row.DeltaDeleteRows == nil && row.DeltaSelectRows == nil {
			continue
		}
		measuredDeltaRows++
		var w, r uint64
		if row.DeltaInsertRows != nil {
			w += *row.DeltaInsertRows
		}
		if row.DeltaUpdateRows != nil {
			w += *row.DeltaUpdateRows
		}
		if row.DeltaDeleteRows != nil {
			w += *row.DeltaDeleteRows
		}
		if row.DeltaSelectRows != nil {
			r += *row.DeltaSelectRows
		}

		key := model.FormatTableKey(row.DatabaseName, row.TableName)
		agg, ok := byTable[key]
		if !ok {
			agg = &tblAgg{dbName: row.DatabaseName, tbl: row.TableName}
			byTable[key] = agg
		}
		agg.writes += w
		agg.reads += r

		h := row.CapturedAt.UTC().Hour()
		if h >= 0 && h < 24 {
			hours[h].WriteRows += w
			hours[h].ReadRows += r
			hourSnapshots[h][row.CapturedAt.UTC()] = struct{}{}
		}
	}

	if measuredDeltaRows == 0 {
		return out
	}

	var peakHour, quietHour *int
	var peakVal, quietVal uint64
	for h := 0; h < 24; h++ {
		hours[h].SampleCount = len(hourSnapshots[h])
		if hours[h].SampleCount == 0 {
			continue
		}
		total := hours[h].WriteRows + hours[h].ReadRows
		if peakHour == nil || total > peakVal {
			hc := h
			peakHour = &hc
			peakVal = total
		}
		if quietHour == nil || total < quietVal {
			hc := h
			quietHour = &hc
			quietVal = total
		}
	}

	allItems := make([]model.DBHealthWorkloadTableItem, 0, len(byTable))
	for key, agg := range byTable {
		total := agg.writes + agg.reads
		var writeRatio float64
		if total > 0 {
			writeRatio = model.RoundTwoDecimals((float64(agg.writes) / float64(total)) * 100.0)
		}
		allItems = append(allItems, model.DBHealthWorkloadTableItem{
			TableKey:       key,
			DatabaseName:   agg.dbName,
			TableName:      agg.tbl,
			Tier:           model.DBHealthTableTierWarm,
			TotalWrites24h: agg.writes,
			TotalReads24h:  agg.reads,
			WriteRatioPct:  writeRatio,
			LifecycleHref:  buildTableLifecycleHref(resourceID, agg.dbName, agg.tbl),
		})
	}
	sort.Slice(allItems, func(i, j int) bool {
		ti := allItems[i].TotalWrites24h + allItems[i].TotalReads24h
		tj := allItems[j].TotalWrites24h + allItems[j].TotalReads24h
		if ti != tj {
			return ti > tj
		}
		return allItems[i].TableKey < allItems[j].TableKey
	})

	// Top active tables -> hot; low-activity tail -> cold.
	hotCutoff := 1
	if len(allItems) > 2 {
		hotCutoff = len(allItems) / 3
		if hotCutoff < 1 {
			hotCutoff = 1
		}
		if hotCutoff > maxHealthHotOrColdTables {
			hotCutoff = maxHealthHotOrColdTables
		}
	}
	for i := range allItems {
		total := allItems[i].TotalWrites24h + allItems[i].TotalReads24h
		if i < hotCutoff && total > 0 {
			allItems[i].Tier = model.DBHealthTableTierHot
			out.HotTables = append(out.HotTables, allItems[i])
		} else if total == 0 || (len(allItems) >= 3 && i >= len(allItems)-hotCutoff) {
			allItems[i].Tier = model.DBHealthTableTierCold
			out.ColdTables = append(out.ColdTables, allItems[i])
		}
	}
	if len(out.ColdTables) > maxHealthHotOrColdTables {
		out.ColdTables = out.ColdTables[:maxHealthHotOrColdTables]
	}

	out.Status = model.DBHealthCheckAvailable
	out.DiurnalUTCHours = hours
	out.PeakHourUTC = peakHour
	out.QuietHourUTC = quietHour
	return out
}

func buildTableLifecycleHref(resourceID uint64, databaseName, tableName string) string {
	q := url.Values{}
	q.Set("targetId", fmt.Sprintf("%d", resourceID))
	if strings.TrimSpace(databaseName) != "" {
		q.Set("database", databaseName)
	}
	q.Set("table", tableName)
	q.Set("panel", "lifecycle")
	return "/databases/dictionary?" + q.Encode()
}

func buildMaintenanceArchiveHref(resourceID uint64, databaseName, tableName string) string {
	q := url.Values{}
	q.Set("tab", "maintenance")
	q.Set("action", "archive")
	if strings.TrimSpace(databaseName) != "" {
		q.Set("database", databaseName)
	}
	if strings.TrimSpace(tableName) != "" {
		q.Set("table", tableName)
	}
	return fmt.Sprintf("/databases/%d/diagnostics?%s", resourceID, q.Encode())
}

func buildDraftChangeHref(resourceID uint64, changeType string) string {
	return fmt.Sprintf("/changes?create=1&resourceId=%d&changeType=%s", resourceID, url.QueryEscape(changeType))
}

func healthStrPtr(s string) *string {
	v := s
	return &v
}

func healthIntPtr(v int) *int {
	c := v
	return &c
}

// EvaluateHealthProfileScore deterministically evaluates all 5 dimensions,
// findings with parameterized safe internal actionHints, weighted 0..100 score,
// A..F/unknown grade, and honest capabilityStatus.
func EvaluateHealthProfileScore(
	resourceID uint64,
	engine string,
	raw dbdiag.RawHealthProfileCollectResult,
	runtimeSignals DBDiagRuntimeStabilitySignals,
	capacityForecast model.DBHealthCapacityForecast,
	workloadProfile model.DBHealthWorkloadProfile,
	policyScopeKey string,
	policyVersion uint64,
	weights model.DBHealthScoringWeights,
	thresholds model.DBHealthScoringThresholds,
) (
	capabilityStatus string,
	capabilityReason *string,
	overallScore *int,
	grade string,
	stored model.DBHealthProfileStoredPayload,
) {
	eng := strings.ToLower(strings.TrimSpace(engine))
	checks := append([]model.DBHealthCheckStatus(nil), raw.Checks...)
	checkMap := make(map[string]model.DBHealthCheckStatus, len(checks))
	for _, ch := range checks {
		checkMap[ch.CheckKey] = ch
	}

	checkOK := func(keys ...string) bool {
		for _, k := range keys {
			if ch, ok := checkMap[k]; ok {
				if ch.Status == model.DBHealthCheckAvailable || ch.Status == model.DBHealthCheckPartial {
					return true
				}
			}
		}
		return false
	}

	findings := make([]model.DBHealthFinding, 0, 16)
	dimDeductions := map[string]int{
		model.DBHealthDimSchemaDesign:     0,
		model.DBHealthDimIndexHygiene:     0,
		model.DBHealthDimStorageBloat:     0,
		model.DBHealthDimCapacityRunway:   0,
		model.DBHealthDimRuntimeStability: 0,
	}

	addFinding := func(f model.DBHealthFinding) {
		dimDeductions[f.Dimension] += f.Deduction
		findings = append(findings, f)
	}

	// --- Dimension 1: schema_design (missing_primary_key + auto_increment_saturation) ---
	schemaMeasurable := checkOK("missing_primary_key", "auto_increment_saturation")
	for _, tbl := range raw.MissingPrimaryKeyTables {
		ded := 15
		sev := model.DBHealthSeverityCritical
		if tbl.EstimatedRows < 1000 && tbl.TotalBytes < uint64(10*bytesPerMiB) {
			ded = 10
			sev = model.DBHealthSeverityWarning
		}
		lh := buildTableLifecycleHref(resourceID, tbl.DatabaseName, tbl.TableName)
		var suggestedSQL *string
		if eng == model.DBDiagEnginePostgreSQL {
			if qS, e1 := schemadiff.QuotePGIdent(tbl.DatabaseName); e1 == nil {
				if qT, e2 := schemadiff.QuotePGIdent(tbl.TableName); e2 == nil {
					suggestedSQL = healthStrPtr(fmt.Sprintf("ALTER TABLE %s.%s ADD COLUMN id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY;", qS, qT))
				}
			}
		} else {
			if qD, e1 := schemadiff.QuoteMySQLIdent(tbl.DatabaseName); e1 == nil {
				if qT, e2 := schemadiff.QuoteMySQLIdent(tbl.TableName); e2 == nil {
					suggestedSQL = healthStrPtr(fmt.Sprintf("ALTER TABLE %s.%s ADD COLUMN `id` BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY FIRST;", qD, qT))
				}
			}
		}
		tableRef := model.FormatTableKey(tbl.DatabaseName, tbl.TableName)
		addFinding(model.DBHealthFinding{
			ID:           fmt.Sprintf("%s:%s", model.DBHealthFindingMissingPrimaryKey, tableRef),
			Code:         model.DBHealthFindingMissingPrimaryKey,
			Dimension:    model.DBHealthDimSchemaDesign,
			Severity:     sev,
			Deduction:    ded,
			DatabaseName: tbl.DatabaseName,
			TableName:    tbl.TableName,
			Title:        "Table without primary key",
			Summary:      fmt.Sprintf("%s lacks a PRIMARY KEY, risking replication row-lookup stalls and online DDL incompatibility.", tableRef),
			Metrics: map[string]any{
				"estimatedRows": tbl.EstimatedRows,
				"totalBytes":    tbl.TotalBytes,
			},
			ActionHint: model.DBHealthActionHint{
				Kind:          model.DBHealthActionDraftDDLChange,
				Label:         "Draft Primary Key DDL",
				Href:          buildDraftChangeHref(resourceID, "database_ddl"),
				LifecycleHref: &lh,
				SuggestedSQL:  suggestedSQL,
			},
		})
	}

	for _, ai := range raw.AutoIncRisks {
		if ai.SaturationPct < thresholds.AutoIncPctWarn {
			continue
		}
		sev := model.DBHealthSeverityWarning
		ded := 15
		if ai.SaturationPct >= thresholds.AutoIncPctCrit {
			sev = model.DBHealthSeverityCritical
			ded = 30
		}
		lh := buildTableLifecycleHref(resourceID, ai.DatabaseName, ai.TableName)
		tableRef := model.FormatTableKey(ai.DatabaseName, ai.TableName)
		colCopy := ai.ColumnName
		var suggestedSQL *string
		if eng != model.DBDiagEnginePostgreSQL {
			if qD, e1 := schemadiff.QuoteMySQLIdent(ai.DatabaseName); e1 == nil {
				if qT, e2 := schemadiff.QuoteMySQLIdent(ai.TableName); e2 == nil {
					if qC, e3 := schemadiff.QuoteMySQLIdent(ai.ColumnName); e3 == nil {
						suggestedSQL = healthStrPtr(fmt.Sprintf("ALTER TABLE %s.%s MODIFY COLUMN %s BIGINT UNSIGNED NOT NULL AUTO_INCREMENT;", qD, qT, qC))
					}
				}
			}
		}
		addFinding(model.DBHealthFinding{
			ID:           fmt.Sprintf("%s:%s:%s", model.DBHealthFindingAutoIncSaturation, tableRef, ai.ColumnName),
			Code:         model.DBHealthFindingAutoIncSaturation,
			Dimension:    model.DBHealthDimSchemaDesign,
			Severity:     sev,
			Deduction:    ded,
			DatabaseName: ai.DatabaseName,
			TableName:    ai.TableName,
			ObjectName:   &colCopy,
			Title:        "Auto-increment headroom saturation",
			Summary:      fmt.Sprintf("%s.%s (%s) is at %.2f%% of its maximum integer capacity (%d / %d).", tableRef, ai.ColumnName, ai.ColumnType, ai.SaturationPct, ai.CurrentValue, ai.MaxValue),
			Metrics: map[string]any{
				"saturationPct": ai.SaturationPct,
				"currentValue":  ai.CurrentValue,
				"maxValue":      ai.MaxValue,
				"columnType":    ai.ColumnType,
			},
			ActionHint: model.DBHealthActionHint{
				Kind:          model.DBHealthActionDraftDDLChange,
				Label:         "Draft BIGINT Migration",
				Href:          buildDraftChangeHref(resourceID, "database_ddl"),
				LifecycleHref: &lh,
				SuggestedSQL:  suggestedSQL,
			},
		})
	}

	// --- Dimension 2: index_hygiene (unused_index + redundant_index + tidb_stale_stats) ---
	indexMeasurable := checkOK("unused_indexes", "redundant_indexes", "tidb_stale_stats")
	minUnusedBytes := uint64(math.Round(thresholds.UnusedIndexMinMiB * bytesPerMiB))
	for _, ui := range raw.UnusedIndexes {
		if ui.IndexSizeBytes != nil && *ui.IndexSizeBytes < minUnusedBytes {
			continue
		}
		lh := buildTableLifecycleHref(resourceID, ui.DatabaseName, ui.TableName)
		tableRef := model.FormatTableKey(ui.DatabaseName, ui.TableName)
		idxCopy := ui.IndexName
		metrics := map[string]any{"indexName": ui.IndexName}
		summary := fmt.Sprintf("Index %s on %s has zero observed reads since stats reset, adding write and storage overhead.", ui.IndexName, tableRef)
		if ui.IndexSizeBytes != nil {
			metrics["indexSizeBytes"] = *ui.IndexSizeBytes
		} else {
			metrics["indexSizeKnown"] = false
			summary = fmt.Sprintf("Index %s on %s has zero observed reads since stats reset (index size unavailable; unusedIndexMinMib threshold could not be evaluated).", ui.IndexName, tableRef)
		}
		var suggestedSQL *string
		if eng == model.DBDiagEnginePostgreSQL {
			if sqlStr := model.FormatPGDropIndexConcurrentlySQL(ui.DatabaseName, ui.IndexName); sqlStr != "" {
				suggestedSQL = &sqlStr
			}
		} else {
			if qD, e1 := schemadiff.QuoteMySQLIdent(ui.DatabaseName); e1 == nil {
				if qT, e2 := schemadiff.QuoteMySQLIdent(ui.TableName); e2 == nil {
					if qI, e3 := schemadiff.QuoteMySQLIdent(ui.IndexName); e3 == nil {
						suggestedSQL = healthStrPtr(fmt.Sprintf("ALTER TABLE %s.%s DROP INDEX %s;", qD, qT, qI))
					}
				}
			}
		}
		addFinding(model.DBHealthFinding{
			ID:           fmt.Sprintf("%s:%s:%s", model.DBHealthFindingUnusedIndex, tableRef, ui.IndexName),
			Code:         model.DBHealthFindingUnusedIndex,
			Dimension:    model.DBHealthDimIndexHygiene,
			Severity:     model.DBHealthSeverityWarning,
			Deduction:    8,
			DatabaseName: ui.DatabaseName,
			TableName:    ui.TableName,
			ObjectName:   &idxCopy,
			Title:        "Unused secondary index",
			Summary:      summary,
			Metrics:      metrics,
			ActionHint: model.DBHealthActionHint{
				Kind:          model.DBHealthActionDraftIndexChange,
				Label:         "Draft Index Drop Change",
				Href:          buildDraftChangeHref(resourceID, "database_ddl"),
				LifecycleHref: &lh,
				SuggestedSQL:  suggestedSQL,
			},
		})
	}

	for _, ri := range raw.RedundantIndexes {
		lh := buildTableLifecycleHref(resourceID, ri.DatabaseName, ri.TableName)
		tableRef := model.FormatTableKey(ri.DatabaseName, ri.TableName)
		idxCopy := ri.IndexName
		var suggestedSQL *string
		if eng == model.DBDiagEnginePostgreSQL {
			if sqlStr := model.FormatPGDropIndexConcurrentlySQL(ri.DatabaseName, ri.IndexName); sqlStr != "" {
				suggestedSQL = &sqlStr
			}
		} else {
			if qD, e1 := schemadiff.QuoteMySQLIdent(ri.DatabaseName); e1 == nil {
				if qT, e2 := schemadiff.QuoteMySQLIdent(ri.TableName); e2 == nil {
					if qI, e3 := schemadiff.QuoteMySQLIdent(ri.IndexName); e3 == nil {
						suggestedSQL = healthStrPtr(fmt.Sprintf("ALTER TABLE %s.%s DROP INDEX %s;", qD, qT, qI))
					}
				}
			}
		}
		addFinding(model.DBHealthFinding{
			ID:           fmt.Sprintf("%s:%s:%s", model.DBHealthFindingRedundantIndex, tableRef, ri.IndexName),
			Code:         model.DBHealthFindingRedundantIndex,
			Dimension:    model.DBHealthDimIndexHygiene,
			Severity:     model.DBHealthSeverityWarning,
			Deduction:    10,
			DatabaseName: ri.DatabaseName,
			TableName:    ri.TableName,
			ObjectName:   &idxCopy,
			Title:        "Redundant prefix-covered index",
			Summary:      fmt.Sprintf("Index %s (%s) on %s is leftmost-prefix covered by %s (%s).", ri.IndexName, strings.Join(ri.IndexColumns, ", "), tableRef, ri.CoveredByIndex, strings.Join(ri.CoveredByColumns, ", ")),
			Metrics: map[string]any{
				"coveredByIndex":   ri.CoveredByIndex,
				"indexColumns":     ri.IndexColumns,
				"coveredByColumns": ri.CoveredByColumns,
			},
			ActionHint: model.DBHealthActionHint{
				Kind:          model.DBHealthActionDraftIndexChange,
				Label:         "Draft Redundant Index Cleanup",
				Href:          buildDraftChangeHref(resourceID, "database_ddl"),
				LifecycleHref: &lh,
				SuggestedSQL:  suggestedSQL,
			},
		})
	}

	for _, st := range raw.TiDBStaleStats {
		sev := model.DBHealthSeverityWarning
		ded := 10
		if st.StalePct >= 50.0 {
			sev = model.DBHealthSeverityCritical
			ded = 15
		}
		lh := buildTableLifecycleHref(resourceID, st.DatabaseName, st.TableName)
		tableRef := model.FormatTableKey(st.DatabaseName, st.TableName)
		var suggestedSQL *string
		if qD, e1 := schemadiff.QuoteMySQLIdent(st.DatabaseName); e1 == nil {
			if qT, e2 := schemadiff.QuoteMySQLIdent(st.TableName); e2 == nil {
				suggestedSQL = healthStrPtr(fmt.Sprintf("ANALYZE TABLE %s.%s;", qD, qT))
			}
		}
		addFinding(model.DBHealthFinding{
			ID:           fmt.Sprintf("%s:%s", model.DBHealthFindingTiDBStaleStats, tableRef),
			Code:         model.DBHealthFindingTiDBStaleStats,
			Dimension:    model.DBHealthDimIndexHygiene,
			Severity:     sev,
			Deduction:    ded,
			DatabaseName: st.DatabaseName,
			TableName:    st.TableName,
			Title:        "Stale TiDB optimizer statistics",
			Summary:      fmt.Sprintf("%s has %.2f%% modified rows (%d / %d) since last ANALYZE, risking suboptimal execution plans.", tableRef, st.StalePct, st.ModifyCount, st.RowCount),
			Metrics: map[string]any{
				"stalePct":    st.StalePct,
				"modifyCount": st.ModifyCount,
				"rowCount":    st.RowCount,
			},
			ActionHint: model.DBHealthActionHint{
				Kind:          model.DBHealthActionInspectLifecycle,
				Label:         "Inspect Table Lifecycle",
				Href:          lh,
				LifecycleHref: &lh,
				SuggestedSQL:  suggestedSQL,
			},
		})
	}

	// --- Dimension 3: storage_bloat (large_table + table_bloat_fragmentation + tidb_mvcc_or_region_skew) ---
	storageMeasurable := checkOK("table_sizes_and_bloat", "table_sizes", "tidb_mvcc_or_region_skew")
	largeTableBytes := uint64(math.Round(thresholds.LargeTableGiB * bytesPerGiB))
	for _, ts := range raw.TableSizes {
		totalBytes := ts.DataBytes + ts.IndexBytes
		tableRef := model.FormatTableKey(ts.DatabaseName, ts.TableName)
		lh := buildTableLifecycleHref(resourceID, ts.DatabaseName, ts.TableName)
		if totalBytes >= largeTableBytes {
			sev := model.DBHealthSeverityWarning
			ded := 10
			if totalBytes >= largeTableBytes*2 {
				sev = model.DBHealthSeverityCritical
				ded = 15
			}
			largeHref := lh
			largeLabel := "Inspect Table Growth & Lifecycle"
			if eng != model.DBDiagEnginePostgreSQL {
				largeHref = buildMaintenanceArchiveHref(resourceID, ts.DatabaseName, ts.TableName)
				largeLabel = "Plan Throttled Data Archive"
			}
			addFinding(model.DBHealthFinding{
				ID:           fmt.Sprintf("%s:%s", model.DBHealthFindingLargeTable, tableRef),
				Code:         model.DBHealthFindingLargeTable,
				Dimension:    model.DBHealthDimStorageBloat,
				Severity:     sev,
				Deduction:    ded,
				DatabaseName: ts.DatabaseName,
				TableName:    ts.TableName,
				Title:        "Large table exceeds size threshold",
				Summary:      fmt.Sprintf("%s occupies %.2f GiB (data + index), exceeding the %.1f GiB governance threshold.", tableRef, float64(totalBytes)/bytesPerGiB, thresholds.LargeTableGiB),
				Metrics: map[string]any{
					"totalBytes":    totalBytes,
					"dataBytes":     ts.DataBytes,
					"indexBytes":    ts.IndexBytes,
					"estimatedRows": ts.EstimatedRows,
				},
				ActionHint: model.DBHealthActionHint{
					Kind:          model.DBHealthActionPlanArchiveOrCleanup,
					Label:         largeLabel,
					Href:          largeHref,
					LifecycleHref: &lh,
				},
			})
		}

		if ts.BloatRatioPct != nil && *ts.BloatRatioPct >= thresholds.BloatPctWarn {
			sev := model.DBHealthSeverityWarning
			ded := 12
			if *ts.BloatRatioPct >= thresholds.BloatPctCrit {
				sev = model.DBHealthSeverityCritical
				ded = 25
			}
			metrics := map[string]any{
				"bloatRatioPct": *ts.BloatRatioPct,
				"totalBytes":    totalBytes,
			}
			if ts.FreeOrDeadBytes != nil {
				metrics["freeOrDeadBytes"] = *ts.FreeOrDeadBytes
			}
			var action model.DBHealthActionHint
			if eng == model.DBDiagEnginePostgreSQL {
				action = model.DBHealthActionHint{
					Kind:          model.DBHealthActionOpenPGAdvisor,
					Label:         "Open PG Maintenance Advisor",
					Href:          fmt.Sprintf("/databases/%d/diagnostics?tab=maintenance", resourceID),
					LifecycleHref: &lh,
				}
			} else {
				action = model.DBHealthActionHint{
					Kind:          model.DBHealthActionPlanArchiveOrCleanup,
					Label:         "Plan Archive or Orphan Cleanup",
					Href:          buildMaintenanceArchiveHref(resourceID, ts.DatabaseName, ts.TableName),
					LifecycleHref: &lh,
				}
			}
			addFinding(model.DBHealthFinding{
				ID:           fmt.Sprintf("%s:%s", model.DBHealthFindingTableBloatFragmentation, tableRef),
				Code:         model.DBHealthFindingTableBloatFragmentation,
				Dimension:    model.DBHealthDimStorageBloat,
				Severity:     sev,
				Deduction:    ded,
				DatabaseName: ts.DatabaseName,
				TableName:    ts.TableName,
				Title:        "High table bloat / fragmentation",
				Summary:      fmt.Sprintf("%s shows %.2f%% reclaimable fragmentation/bloat (warn %.0f%%, crit %.0f%%).", tableRef, *ts.BloatRatioPct, thresholds.BloatPctWarn, thresholds.BloatPctCrit),
				Metrics:      metrics,
				ActionHint:   action,
			})
		}
	}

	for _, rs := range raw.TiDBRegionSkews {
		lh := buildTableLifecycleHref(resourceID, rs.DatabaseName, rs.TableName)
		tableRef := model.FormatTableKey(rs.DatabaseName, rs.TableName)
		addFinding(model.DBHealthFinding{
			ID:           fmt.Sprintf("%s:%s", model.DBHealthFindingTiDBMVCCOrRegionSkew, tableRef),
			Code:         model.DBHealthFindingTiDBMVCCOrRegionSkew,
			Dimension:    model.DBHealthDimStorageBloat,
			Severity:     model.DBHealthSeverityWarning,
			Deduction:    12,
			DatabaseName: rs.DatabaseName,
			TableName:    rs.TableName,
			Title:        "TiKV empty-region / MVCC skew",
			Summary:      fmt.Sprintf("%s spans %d TiKV regions with %d near-empty regions, indicating possible region fragmentation or MVCC GC backlog.", tableRef, rs.RegionCount, rs.EmptyRegionCount),
			Metrics: map[string]any{
				"regionCount":      rs.RegionCount,
				"emptyRegionCount": rs.EmptyRegionCount,
				"approxTotalBytes": rs.ApproxTotalBytes,
			},
			ActionHint: model.DBHealthActionHint{
				Kind:          model.DBHealthActionInspectLifecycle,
				Label:         "Inspect Table Lifecycle",
				Href:          lh,
				LifecycleHref: &lh,
			},
		})
	}

	// --- Dimension 4: capacity_runway ---
	capacityMeasurable := capacityForecast.TotalStorageBytes != nil
	if capacityForecast.TotalStorageBytes != nil {
		if *capacityForecast.TotalStorageBytes >= capacityForecast.ThresholdBytes {
			addFinding(model.DBHealthFinding{
				ID:        fmt.Sprintf("%s:instance", model.DBHealthFindingCapacityRunwayRisk),
				Code:      model.DBHealthFindingCapacityRunwayRisk,
				Dimension: model.DBHealthDimCapacityRunway,
				Severity:  model.DBHealthSeverityCritical,
				Deduction: 40,
				Title:     "Storage threshold exceeded",
				Summary:   fmt.Sprintf("Measured storage (%.2f GiB) has already reached or exceeded the %.1f GiB capacity threshold.", float64(*capacityForecast.TotalStorageBytes)/bytesPerGiB, thresholds.CapacityTargetGiB),
				Metrics: map[string]any{
					"totalStorageBytes": *capacityForecast.TotalStorageBytes,
					"thresholdBytes":    capacityForecast.ThresholdBytes,
				},
				ActionHint: model.DBHealthActionHint{
					Kind:  model.DBHealthActionPlanArchiveOrCleanup,
					Label: "Plan Throttled Data Archive",
					Href:  buildMaintenanceArchiveHref(resourceID, "", ""),
				},
			})
		} else if capacityForecast.DaysUntilThreshold != nil && int(*capacityForecast.DaysUntilThreshold) <= thresholds.RunwayDaysWarn {
			days := *capacityForecast.DaysUntilThreshold
			sev := model.DBHealthSeverityWarning
			ded := 20
			if int(days) <= thresholds.RunwayDaysCrit {
				sev = model.DBHealthSeverityCritical
				ded = 35
			}
			metrics := map[string]any{
				"daysUntilThreshold": days,
				"totalStorageBytes":  *capacityForecast.TotalStorageBytes,
				"thresholdBytes":     capacityForecast.ThresholdBytes,
			}
			if capacityForecast.EstimatedDailyGrowthBytes != nil {
				metrics["estimatedDailyGrowthBytes"] = *capacityForecast.EstimatedDailyGrowthBytes
			}
			addFinding(model.DBHealthFinding{
				ID:        fmt.Sprintf("%s:instance", model.DBHealthFindingCapacityRunwayRisk),
				Code:      model.DBHealthFindingCapacityRunwayRisk,
				Dimension: model.DBHealthDimCapacityRunway,
				Severity:  sev,
				Deduction: ded,
				Title:     "Capacity runway approaching threshold",
				Summary:   fmt.Sprintf("Projected storage growth reaches the %.1f GiB threshold in approximately %d days.", thresholds.CapacityTargetGiB, days),
				Metrics:   metrics,
				ActionHint: model.DBHealthActionHint{
					Kind:  model.DBHealthActionInspectWorkload,
					Label: "Inspect High-Write Tables",
					Href:  fmt.Sprintf("/databases/%d/diagnostics?tab=workload", resourceID),
				},
			})
		}
	}

	// --- Dimension 5: runtime_stability (PG XID wraparound + diagnostic overview instability) ---
	runtimeMeasurable := runtimeSignals.Available || raw.PGXIDHealth != nil
	if raw.PGXIDHealth != nil {
		xidPct := model.RoundTwoDecimals((float64(raw.PGXIDHealth.XIDAge) / 2147483647.0) * 100.0)
		if xidPct >= 25.0 {
			sev := model.DBHealthSeverityWarning
			ded := 20
			if xidPct >= 50.0 {
				sev = model.DBHealthSeverityCritical
				ded = 40
			}
			addFinding(model.DBHealthFinding{
				ID:        fmt.Sprintf("%s:instance", model.DBHealthFindingPGXIDWraparound),
				Code:      model.DBHealthFindingPGXIDWraparound,
				Dimension: model.DBHealthDimRuntimeStability,
				Severity:  sev,
				Deduction: ded,
				Title:     "PostgreSQL XID wraparound age elevated",
				Summary:   fmt.Sprintf("Cluster max XID age reached %.2f%% of wraparound limit (%d).", xidPct, raw.PGXIDHealth.XIDAge),
				Metrics: map[string]any{
					"xidAge":           raw.PGXIDHealth.XIDAge,
					"xidWraparoundPct": xidPct,
				},
				ActionHint: model.DBHealthActionHint{
					Kind:  model.DBHealthActionOpenPGAdvisor,
					Label: "Open PG Maintenance Advisor",
					Href:  fmt.Sprintf("/databases/%d/diagnostics?tab=maintenance", resourceID),
				},
			})
		}
	}

	if runtimeSignals.Available && (runtimeSignals.Status == model.DBDiagStatusCritical || runtimeSignals.Status == model.DBDiagStatusWarning) {
		sev := model.DBHealthSeverityWarning
		ded := 15
		if runtimeSignals.Status == model.DBDiagStatusCritical {
			sev = model.DBHealthSeverityCritical
			ded = 30
		}
		metrics := map[string]any{"diagnosticStatus": runtimeSignals.Status}
		if runtimeSignals.ReplicationLagMs != nil {
			metrics["replicationLagMs"] = *runtimeSignals.ReplicationLagMs
		}
		if runtimeSignals.BlockedSessions != nil {
			metrics["blockedSessions"] = *runtimeSignals.BlockedSessions
		}
		if runtimeSignals.MaxLockWaitMs != nil {
			metrics["maxLockWaitMs"] = *runtimeSignals.MaxLockWaitMs
		}
		if runtimeSignals.DeadlockDelta != nil {
			metrics["deadlockDelta"] = *runtimeSignals.DeadlockDelta
		}
		addFinding(model.DBHealthFinding{
			ID:        fmt.Sprintf("%s:instance", model.DBHealthFindingRuntimeInstability),
			Code:      model.DBHealthFindingRuntimeInstability,
			Dimension: model.DBHealthDimRuntimeStability,
			Severity:  sev,
			Deduction: ded,
			Title:     "Replication or lock runtime instability",
			Summary:   fmt.Sprintf("Latest live diagnostics reported %s runtime posture (locks, deadlocks, or replication lag).", runtimeSignals.Status),
			Metrics:   metrics,
			ActionHint: model.DBHealthActionHint{
				Kind:  model.DBHealthActionInspectWorkload,
				Label: "Open Live Diagnostics",
				Href:  fmt.Sprintf("/databases/%d/diagnostics?tab=workload", resourceID),
			},
		})
	}

	// Count across ALL findings and sort strictly (critical > warning > info,
	// deduction DESC, ID ASC) BEFORE applying the 80-item display cap so critical
	// issues like capacity exhaustion are never dropped behind warnings.
	critCount := 0
	warnCount := 0
	dimFindingCount := map[string]int{}
	for _, f := range findings {
		dimFindingCount[f.Dimension]++
		if f.Severity == model.DBHealthSeverityCritical {
			critCount++
		} else if f.Severity == model.DBHealthSeverityWarning {
			warnCount++
		}
	}

	sevRank := func(s string) int {
		switch s {
		case model.DBHealthSeverityCritical:
			return 0
		case model.DBHealthSeverityWarning:
			return 1
		default:
			return 2
		}
	}
	sort.Slice(findings, func(i, j int) bool {
		if sevRank(findings[i].Severity) != sevRank(findings[j].Severity) {
			return sevRank(findings[i].Severity) < sevRank(findings[j].Severity)
		}
		if findings[i].Deduction != findings[j].Deduction {
			return findings[i].Deduction > findings[j].Deduction
		}
		return findings[i].ID < findings[j].ID
	})
	if len(findings) > maxHealthFindings {
		findings = findings[:maxHealthFindings]
	}

	// Build 5 canonical dimensions in stable order.
	type dimSpec struct {
		key        string
		weight     int
		measurable bool
		emptyMsg   string
	}
	specs := []dimSpec{
		{model.DBHealthDimSchemaDesign, weights.SchemaDesign, schemaMeasurable, "Schema checks passed with no primary-key or auto-increment issues."},
		{model.DBHealthDimIndexHygiene, weights.IndexHygiene, indexMeasurable, "Index hygiene checks passed with no unused or redundant indexes."},
		{model.DBHealthDimStorageBloat, weights.StorageBloat, storageMeasurable, "Table size and bloat checks are within configured thresholds."},
		{model.DBHealthDimCapacityRunway, weights.CapacityRunway, capacityMeasurable, "Projected storage runway is within configured capacity limits."},
		{model.DBHealthDimRuntimeStability, weights.RuntimeStability, runtimeMeasurable, "Runtime locks, replication, and transaction health are stable."},
	}

	dimensions := make([]model.DBHealthDimensionScore, 0, len(specs))
	weightedSum := 0.0
	activeWeight := 0
	for _, sp := range specs {
		if !sp.measurable {
			dimensions = append(dimensions, model.DBHealthDimensionScore{
				Key:       sp.key,
				Score:     nil,
				Weight:    sp.weight,
				Deduction: 0,
				Status:    model.DBHealthCheckUnavailable,
				Summary:   "Required telemetry checks were unavailable or unsupported.",
			})
			continue
		}
		ded := dimDeductions[sp.key]
		if ded > 100 {
			ded = 100
		}
		sc := 100 - ded
		sumText := sp.emptyMsg
		if cnt := dimFindingCount[sp.key]; cnt > 0 {
			sumText = fmt.Sprintf("%d actionable finding(s) reducing dimension score by %d.", cnt, ded)
		}
		dimensions = append(dimensions, model.DBHealthDimensionScore{
			Key:       sp.key,
			Score:     healthIntPtr(sc),
			Weight:    sp.weight,
			Deduction: ded,
			Status:    model.DBHealthCheckAvailable,
			Summary:   sumText,
		})
		weightedSum += float64(sc) * float64(sp.weight)
		activeWeight += sp.weight
	}

	// Determine honest overall capabilityStatus & score.
	succeededChecks := 0
	deniedChecks := 0
	failedChecks := 0
	for _, ch := range checks {
		switch ch.Status {
		case model.DBHealthCheckAvailable:
			succeededChecks++
		case model.DBHealthCheckPartial:
			succeededChecks++
			failedChecks++
		case model.DBHealthCheckPermissionDenied:
			deniedChecks++
			failedChecks++
		case model.DBHealthCheckUnavailable:
			failedChecks++
		case model.DBHealthCheckUnsupported:
			// Engine-native unsupported checks do not mark an otherwise healthy target as broken.
		}
	}

	measurableDimensions := 0
	for _, d := range dimensions {
		if d.Score != nil {
			measurableDimensions++
		}
	}

	if succeededChecks == 0 || measurableDimensions == 0 {
		overallScore = nil
		grade = model.DBHealthGradeUnknown
		if deniedChecks > 0 {
			capabilityStatus = model.DBHealthCapPermissionDenied
			capabilityReason = healthStrPtr("All scored health profile checks were denied by target database privileges.")
		} else {
			capabilityStatus = model.DBHealthCapUnavailable
			capabilityReason = healthStrPtr("No scored health profile dimensions succeeded against the target database.")
		}
	} else {
		var finalScore int
		if activeWeight > 0 {
			finalScore = int(math.Round(weightedSum / float64(activeWeight)))
		} else {
			// All weights on measurable dimensions happened to be 0; compute unweighted mean of measurable dimensions.
			mCount := 0
			mSum := 0
			for _, d := range dimensions {
				if d.Score != nil {
					mSum += *d.Score
					mCount++
				}
			}
			if mCount > 0 {
				finalScore = int(math.Round(float64(mSum) / float64(mCount)))
			}
		}
		if finalScore < 0 {
			finalScore = 0
		}
		if finalScore > 100 {
			finalScore = 100
		}
		overallScore = healthIntPtr(finalScore)
		grade = model.GradeForHealthScore(overallScore)
		if failedChecks > 0 {
			capabilityStatus = model.DBHealthCapPartial
			capabilityReason = healthStrPtr("One or more diagnostic checks were permission-denied or unavailable; overall score reflects measurable dimensions only.")
		} else {
			capabilityStatus = model.DBHealthCapAvailable
		}
	}

	stored = model.DBHealthProfileStoredPayload{
		CapabilityReason: capabilityReason,
		Dimensions:       dimensions,
		Checks:           checks,
		Findings:         findings,
		CapacityForecast: capacityForecast,
		WorkloadProfile:  workloadProfile,
		CriticalFindings: critCount,
		WarningFindings:  warnCount,
	}
	return capabilityStatus, capabilityReason, overallScore, grade, stored
}
