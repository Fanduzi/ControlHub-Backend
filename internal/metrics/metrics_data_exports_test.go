package metrics

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRegistry_DataExportMetrics(t *testing.T) {
	r := NewRegistry("1.12.0")
	r.RecordDataExport("mysql", "submitted")
	r.RecordDataExport("postgresql", "ready")
	r.RecordDataExport("tidb", "consumed")
	r.RecordDataExportDownload("postgresql", "csv")
	r.RecordDataExportDownload("mysql", "json")
	r.RecordDataExportDownload("tidb", "xlsx")

	rec := httptest.NewRecorder()
	r.Handler("").ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`controlhub_data_exports_total{engine="mysql",outcome="submitted"} 1`,
		`controlhub_data_exports_total{engine="postgresql",outcome="ready"} 1`,
		`controlhub_data_exports_total{engine="tidb",outcome="consumed"} 1`,
		`controlhub_data_export_downloads_total{engine="postgresql",format="csv"} 1`,
		`controlhub_data_export_downloads_total{engine="mysql",format="json"} 1`,
		`controlhub_data_export_downloads_total{engine="tidb",format="xlsx"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics output missing %q", want)
		}
	}
}
