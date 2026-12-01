package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// A personal token may discover the approved non-SQL workbook engines, but the
// client still refuses anything the server should never send: an unknown engine,
// a name carrying the credential, or a malformed generation.
func TestCrossEngineTargetDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		wantErr bool
	}{
		{
			name: "approved redis and mongo names",
			body: `{"items":[` +
				`{"resourceId":7,"displayName":"Cache","engine":"redis","schemaPreview":[{"kind":"redis_key","name":"order:101"}],"redisSearchPrefixes":["order:"]},` +
				`{"resourceId":8,"displayName":"Ledger","engine":"mongodb","mongoPaging":true,"schemaPreview":[{"kind":"mongo_collection","name":"orders"},{"kind":"mongo_field","name":"status","parent":"orders"}]},` +
				`{"resourceId":9,"displayName":"Events","engine":"clickhouse","clickHouseGeneration":"` + fixtureGeneration + `","schemaPreview":[{"kind":"clickhouse_table","name":"events"}]}]}`,
		},
		{name: "unknown engine", body: `{"items":[{"resourceId":7,"displayName":"Odd","engine":"oracle"}]}`, wantErr: true},
		{name: "credential in a name", body: `{"items":[{"resourceId":7,"displayName":"Cache","engine":"redis","schemaPreview":[{"kind":"redis_key","name":"chmp_cross_engine_fixture:order"}]}]}`, wantErr: true},
		{name: "malformed generation", body: `{"items":[{"resourceId":9,"displayName":"Events","engine":"clickhouse","clickHouseGeneration":"nope"}]}`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte(tc.body))
			}))
			defer fixture.Close()
			up, err := newUpstream(fixture.URL, "chmp_cross_engine_fixture", true)
			if err != nil {
				t.Fatal(err)
			}
			_, err = up.targets(t.Context(), 1, 0, "")
			if (err != nil) != tc.wantErr {
				t.Fatalf("targets() error = %v, wantErr %t", err, tc.wantErr)
			}
		})
	}
}

const fixtureGeneration = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
