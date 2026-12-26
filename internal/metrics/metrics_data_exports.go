package metrics

import (
	"fmt"
	"strings"
	"sync/atomic"
)

// Closed low-cardinality label allowlists for v1.12.0 Governed Asynchronous Data Export Tickets.
var (
	dataExportEngines  = []string{"mysql", "postgresql", "tidb"}
	dataExportOutcomes = []string{"approved", "cancelled", "consumed", "expired", "failed", "ready", "rejected", "revoked", "submitted"}
	dataExportFormats  = []string{"csv", "json", "xlsx"}
)

type dataExportMetrics struct {
	tickets   map[pairKey]*atomic.Uint64
	downloads map[pairKey]*atomic.Uint64
}

func newDataExportMetrics() *dataExportMetrics {
	m := &dataExportMetrics{
		tickets:   make(map[pairKey]*atomic.Uint64, len(dataExportEngines)*len(dataExportOutcomes)),
		downloads: make(map[pairKey]*atomic.Uint64, len(dataExportEngines)*len(dataExportFormats)),
	}
	for _, eng := range dataExportEngines {
		for _, out := range dataExportOutcomes {
			m.tickets[pairKey{eng, out}] = &atomic.Uint64{}
		}
		for _, fmtName := range dataExportFormats {
			m.downloads[pairKey{eng, fmtName}] = &atomic.Uint64{}
		}
	}
	return m
}

// RecordDataExport increments controlhub_data_exports_total{engine,outcome}.
func (r *Registry) RecordDataExport(engine, outcome string) {
	if r == nil || r.dataExports == nil {
		return
	}
	eng := normalizeDataExportEngine(engine)
	out := normalizeClosedEnum(outcome, dataExportOutcomes, "")
	if out == "" {
		return
	}
	if c := r.dataExports.tickets[pairKey{eng, out}]; c != nil {
		c.Add(1)
	}
}

// RecordDataExportDownload increments controlhub_data_export_downloads_total{engine,format}.
func (r *Registry) RecordDataExportDownload(engine, format string) {
	if r == nil || r.dataExports == nil {
		return
	}
	eng := normalizeDataExportEngine(engine)
	fmtName := normalizeClosedEnum(format, dataExportFormats, "csv")
	if c := r.dataExports.downloads[pairKey{eng, fmtName}]; c != nil {
		c.Add(1)
	}
}

func normalizeDataExportEngine(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "postgresql", "postgres", "pg":
		return "postgresql"
	case "tidb":
		return "tidb"
	default:
		return "mysql"
	}
}

func (m *dataExportMetrics) writePrometheus(b *strings.Builder) {
	if m == nil {
		return
	}
	fmt.Fprintf(b, "# HELP controlhub_data_exports_total Total governed asynchronous data export ticket lifecycle outcomes by engine and outcome.\n")
	fmt.Fprintf(b, "# TYPE controlhub_data_exports_total counter\n")
	for _, eng := range dataExportEngines {
		for _, out := range dataExportOutcomes {
			fmt.Fprintf(b, "controlhub_data_exports_total{engine=%q,outcome=%q} %d\n", eng, out, m.tickets[pairKey{eng, out}].Load())
		}
	}

	fmt.Fprintf(b, "# HELP controlhub_data_export_downloads_total Total authenticated requester data export archive downloads by engine and format.\n")
	fmt.Fprintf(b, "# TYPE controlhub_data_export_downloads_total counter\n")
	for _, eng := range dataExportEngines {
		for _, fmtName := range dataExportFormats {
			fmt.Fprintf(b, "controlhub_data_export_downloads_total{engine=%q,format=%q} %d\n", eng, fmtName, m.downloads[pairKey{eng, fmtName}].Load())
		}
	}
}
