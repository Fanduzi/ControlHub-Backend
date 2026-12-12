package mysql

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/fan/controlhub/internal/model"
)

func TestProbeBucketWindowBounds(t *testing.T) {
	t.Run("mid-hour cutoff never admits samples older than windowStart", func(t *testing.T) {
		now := time.Date(2026, 12, 12, 12, 30, 0, 0, time.UTC)

		// 30d window: [2026-11-12 13:00, 2026-12-12 12:00] => exact 720 buckets.
		s30, e30 := probeBucketWindowBounds(now.Add(-30*24*time.Hour), now)
		wantS30 := time.Date(2026, 11, 12, 13, 0, 0, 0, time.UTC)
		wantE := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		if !s30.Equal(wantS30) || !e30.Equal(wantE) {
			t.Fatalf("30d bounds = [%s, %s], want [%s, %s]", s30, e30, wantS30, wantE)
		}
		if buckets := int(e30.Sub(s30)/time.Hour) + 1; buckets != 720 {
			t.Fatalf("30d bucket count = %d, want 720", buckets)
		}
		// Sample 20m before 30d cutoff (12:10 -> bucket 12:00) is strictly < s30 (excluded).
		staleBucket := time.Date(2026, 11, 12, 12, 10, 0, 0, time.UTC).Truncate(time.Hour)
		if !staleBucket.Before(s30) {
			t.Fatalf("stale 12:10 sample bucket %s must be excluded (< %s)", staleBucket, s30)
		}

		// 6h burn window: [07:00, 12:00] => exact 6 buckets.
		s6, e6 := probeBucketWindowBounds(now.Add(-6*time.Hour), now)
		if !s6.Equal(time.Date(2026, 12, 12, 7, 0, 0, 0, time.UTC)) || !e6.Equal(wantE) {
			t.Fatalf("6h bounds = [%s, %s]", s6, e6)
		}
		if buckets := int(e6.Sub(s6)/time.Hour) + 1; buckets != 6 {
			t.Fatalf("6h bucket count = %d, want 6", buckets)
		}

		// 1h burn window: [12:00, 12:00] => exact 1 bucket (live current hour visible, 11:10 excluded).
		s1, e1 := probeBucketWindowBounds(now.Add(-1*time.Hour), now)
		if !s1.Equal(wantE) || !e1.Equal(wantE) {
			t.Fatalf("1h bounds = [%s, %s], want [%s, %s]", s1, e1, wantE, wantE)
		}
		if buckets := int(e1.Sub(s1)/time.Hour) + 1; buckets != 1 {
			t.Fatalf("1h bucket count = %d, want 1", buckets)
		}
	})

	t.Run("exact top of hour admits boundary hour and excludes prior hour", func(t *testing.T) {
		now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		s30, e30 := probeBucketWindowBounds(now.Add(-30*24*time.Hour), now)
		if !s30.Equal(time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)) || !e30.Equal(now) {
			t.Fatalf("exact-hour 30d bounds = [%s, %s]", s30, e30)
		}
		// One microsecond later immediately advances startBucket to 13:00 (720 buckets).
		nowPlus1us := now.Add(time.Microsecond)
		s30Next, e30Next := probeBucketWindowBounds(nowPlus1us.Add(-30*24*time.Hour), nowPlus1us)
		if !s30Next.Equal(time.Date(2026, 11, 12, 13, 0, 0, 0, time.UTC)) || !e30Next.Equal(now) {
			t.Fatalf("+1us 30d bounds = [%s, %s]", s30Next, e30Next)
		}
	})
}

func TestResourceCreatedAtUTCFromAgeSeconds(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 30, 0, 0, time.UTC)
	if got := resourceCreatedAtUTCFromAgeSeconds(now, 1800); !got.Equal(now.Add(-30 * time.Minute)) {
		t.Fatalf("age 1800s = %s, want %s", got, now.Add(-30*time.Minute))
	}
	if got := resourceCreatedAtUTCFromAgeSeconds(now, -45); !got.Equal(now) {
		t.Fatalf("negative age must clamp to nowUTC, got %s", got)
	}
}

func TestSanitizeStatusMaintenanceName(t *testing.T) {
	if got := sanitizeStatusMaintenanceName("  DB Patch <v2.1>\t\n "); got != "DB Patch v2.1" {
		t.Fatalf("sanitizeStatusMaintenanceName = %q, want %q", got, "DB Patch v2.1")
	}
	if got := sanitizeStatusMaintenanceName("<> \x00\x1f"); got != "Scheduled Maintenance" {
		t.Fatalf("all-stripped fallback = %q, want %q", got, "Scheduled Maintenance")
	}
}

func TestStatusOverviewBatchesProbeSLOQueriesIntoSingleQuery(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	// Must run all reads inside ONE read-only REPEATABLE READ transaction (pi P2).
	mock.ExpectBegin()

	nowStr := "2026-12-12 12:30:00.000000"
	// 1. DB UTC clock
	mock.ExpectQuery(`select date_format\(utc_timestamp\(6\)`).
		WillReturnRows(sqlmock.NewRows([]string{"now"}).AddRow(nowStr))

	// 2. 3 published components (with session-consistent age seconds)
	mock.ExpectQuery(`from status_page_components c`).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "resource_id", "display_name", "component_group", "description", "display_order", "health_status", "age_sec",
		}).
			AddRow(1, 101, "API", "Core", "", 1, "healthy", 86400).
			AddRow(2, 102, "Auth", "Core", "", 2, "healthy", 86400).
			AddRow(3, 103, "Billing", "Core", "", 3, "healthy", 86400))

	// 3. Health observations
	mock.ExpectQuery(`from resource_health_observations`).
		WillReturnRows(sqlmock.NewRows([]string{"resource_id", "health_status", "observed_at", "observer"}))

	// 4. Active 30d probe_availability SLOs for all 3 components
	mock.ExpectQuery(`from service_slos s`).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "resource_id", "sli_kind", "target_value", "window_days", "severity_filter",
			"burn_rate_fast_threshold", "burn_rate_slow_threshold",
		}).
			AddRow(10, 101, model.SLIKindProbeAvailability, 99.9, 30, "all", 14.4, 6.0).
			AddRow(11, 102, model.SLIKindProbeAvailability, 99.5, 30, "all", 14.4, 6.0).
			AddRow(12, 103, model.SLIKindProbeAvailability, 99.0, 30, "all", 14.4, 6.0))

	// 5. EXACTLY ONE batched query against resource_health_probe_buckets covering all 3 resources!
	// Resource 101 -> 99/100 (99.0%), Resource 102 -> 100/100 (100.0%), Resource 103 -> no rows (nil / insufficient_data).
	mock.ExpectQuery(`from resource_health_probe_buckets`).
		WillReturnRows(sqlmock.NewRows([]string{
			"resource_id",
			"w_h", "w_w", "w_c", "w_u",
			"h6_h", "h6_w", "h6_c", "h6_u",
			"h1_h", "h1_w", "h1_c", "h1_u",
		}).
			AddRow(101, 99, 0, 1, 0, 10, 0, 0, 0, 5, 0, 0, 0).
			AddRow(102, 50, 0, 0, 0, 10, 0, 0, 0, 5, 0, 0, 0))

	// 6. Active open incidents pass (zero users/roles join)
	mock.ExpectQuery(`with ranked as`).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "incident_id", "incident_key", "status", "severity", "resource_id",
			"resolved_raw", "status_phase", "impact_level", "headline", "message",
			"created_raw", "updated_raw",
		}))

	// 7. Recent resolved incidents pass (zero users/roles join)
	mock.ExpectQuery(`with eligible as`).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "incident_id", "incident_key", "status", "severity", "resource_id",
			"resolved_raw", "status_phase", "impact_level", "headline", "message",
			"created_raw", "updated_raw",
		}))

	// 8. Maintenance windows (including HTML angle brackets to verify P2-1 sanitization)
	mock.ExpectQuery(`from governance_windows w`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "starts_at", "ends_at", "resource_id"}).
			AddRow(55, "DB Upgrade <prod>", "2026-12-12 14:00:00.000000", "2026-12-12 15:00:00.000000", 101))

	mock.ExpectRollback()

	repo := NewStatusPageRepository(db)
	overview, err := repo.GetStatusOverview(context.Background())
	if err != nil {
		t.Fatalf("GetStatusOverview: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected query count or unmet SQL expectations: %v", err)
	}
	if len(overview.MaintenanceWindows) != 1 || overview.MaintenanceWindows[0].Name != "DB Upgrade prod" {
		t.Fatalf("maintenance window name sanitization failed: %+v", overview.MaintenanceWindows)
	}
	if len(overview.Groups) != 1 || len(overview.Groups[0].Components) != 3 {
		t.Fatalf("expected 1 group with 3 components, got %+v", overview.Groups)
	}
	comps := overview.Groups[0].Components
	if comps[0].SLO30d == nil || comps[0].SLO30d.ActualPercent == nil || math.Abs(*comps[0].SLO30d.ActualPercent-99.0) > 1e-6 {
		t.Fatalf("comp[0] SLO30d = %+v, want 99.0%%", comps[0].SLO30d)
	}
	if comps[1].SLO30d == nil || comps[1].SLO30d.ActualPercent == nil || math.Abs(*comps[1].SLO30d.ActualPercent-100.0) > 1e-6 {
		t.Fatalf("comp[1] SLO30d = %+v, want 100.0%%", comps[1].SLO30d)
	}
	if comps[2].SLO30d == nil || comps[2].SLO30d.ActualPercent != nil || comps[2].SLO30d.DataStatus != model.SLODataStatusInsufficientData {
		t.Fatalf("comp[2] SLO30d = %+v, want nil actualPercent / insufficient_data", comps[2].SLO30d)
	}
}
