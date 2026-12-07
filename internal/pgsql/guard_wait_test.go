package pgsql

import (
	"errors"
	"testing"
)

func TestGuardPG_RejectsAllSleepFunctions(t *testing.T) {
	t.Parallel()

	for _, stmt := range []string{
		"SELECT pg_sleep(1)",
		"SELECT pg_sleep_for('1 second'::interval)",
		"SELECT pg_sleep_until(now())",
	} {
		_, err := GuardPG(stmt)
		var rej *RejectError
		if !errors.As(err, &rej) || rej.Code != "query_not_allowed" {
			t.Fatalf("GuardPG(%q) error = %v, want RejectError(query_not_allowed)", stmt, err)
		}
	}
}
