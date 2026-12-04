package service

import (
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func TestDependencyFreshnessUsesOnlyEvidenceBySymptomTime(t *testing.T) {
	at := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	from := at.Add(-deploymentWindow)
	before, after := at.Add(-time.Minute), at.Add(time.Minute)
	for _, tc := range []struct {
		name          string
		result        model.CollectorScanResult
		attempt, seen time.Time
		missing       *time.Time
		want          int
	}{
		{"current at symptom", model.CollectorScanResultComplete, before, before, nil, dependencyCurrent},
		{"stale failed before symptom", model.CollectorScanResultFailed, before, before, nil, dependencyStale},
		{"incomplete after symptom", model.CollectorScanResultIncomplete, after, before, nil, dependencyUnknown},
		{"missing before symptom", model.CollectorScanResultComplete, before, before, &before, dependencyStale},
		{"missing after symptom", model.CollectorScanResultComplete, before, before, &after, dependencyUnknown},
		{"first success after symptom", model.CollectorScanResultComplete, after, after, nil, dependencyUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			edge := model.TopologyEdge{ToResourceID: 91, RecordedAt: before}
			catalog := &model.GitServiceCatalog{DatabaseResourceID: 91, LastAttemptResult: tc.result,
				LastAttemptAt: tc.attempt, LastSuccessAt: tc.seen, MissingSince: tc.missing}
			if got := dependencyAge(edge, catalog, from, at); got != tc.want {
				t.Fatalf("freshness = %s, want %s", dependencyFreshness[got], dependencyFreshness[tc.want])
			}
			// Secondary dependency declared in DependencyResourceIDs follows the same freshness rules.
			multiEdge := model.TopologyEdge{ToResourceID: 92, RecordedAt: before}
			multiCatalog := &model.GitServiceCatalog{DatabaseResourceID: 91, DependencyResourceIDs: []uint64{91, 92}, LastAttemptResult: tc.result,
				LastAttemptAt: tc.attempt, LastSuccessAt: tc.seen, MissingSince: tc.missing}
			if got := dependencyAge(multiEdge, multiCatalog, from, at); got != tc.want {
				t.Fatalf("multi-dependency freshness = %s, want %s", dependencyFreshness[got], dependencyFreshness[tc.want])
			}
		})
	}
}
