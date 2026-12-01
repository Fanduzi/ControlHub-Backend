package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMCPRedisRejectsUnexpectedWireResults(t *testing.T) {
	const token = "chmp_redis_wire_fixture"
	const body = `{"executionId":1,"targetResourceId":7,"engine":"redis","status":"success","columns":[{"name":"value","copyAllowed":true,"displayMode":"raw_copy_allowed"}],"truncated":false,`
	for _, tc := range []struct {
		name, fields string
		valid        bool
	}{
		{"one value", `"rows":[["open"]],"rowCount":1,"cellTruncated":[[false]]`, true},
		{"extra value", `"rows":[["open"],["done"]],"rowCount":2,"cellTruncated":[[false],[false]]`, false},
		{"extra field", `"rows":[["open"]],"rowCount":1,"cellTruncated":[[false]],"private":"fixture"`, false},
		{"missing truncation evidence", `"rows":[["open"]],"rowCount":1`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					fmt.Fprint(w, `{"items":[{"resourceId":7,"displayName":"Orders","engine":"redis","schemaPreview":[{"kind":"redis_key","name":"order:101"}]}]}`)
					return
				}
				fmt.Fprint(w, body+tc.fields+"}")
			}))
			defer server.Close()
			up, err := newUpstream(server.URL, token, true)
			if err != nil {
				t.Fatal(err)
			}
			result, _, err := up.runQuery(t.Context(), nil, queryInput{TargetID: 7, Statement: "GET order:101"})
			if (err == nil && result != nil) != tc.valid {
				t.Fatalf("valid=%t: got %v", tc.valid, err)
			}
		})
	}
}
