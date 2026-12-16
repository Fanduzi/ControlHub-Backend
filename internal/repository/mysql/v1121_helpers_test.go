package mysql

import "testing"

func TestNullableUint64MetricPtrPreservesZero(t *testing.T) {
	t.Parallel()

	if got := nullableUint64MetricPtr(nil); got != nil {
		t.Fatalf("nullableUint64MetricPtr(nil) = %v, want nil", got)
	}
	zero := uint64(0)
	if got := nullableUint64MetricPtr(&zero); got != uint64(0) {
		t.Fatalf("nullableUint64MetricPtr(&0) = %#v, want uint64(0)", got)
	}
	five := uint64(5)
	if got := nullableUint64MetricPtr(&five); got != uint64(5) {
		t.Fatalf("nullableUint64MetricPtr(&5) = %#v, want uint64(5)", got)
	}

	// FK helper nullableUint64Ptr stays untouched (0 -> nil for nullable FKs).
	if got := nullableUint64Ptr(&zero); got != nil {
		t.Fatalf("nullableUint64Ptr(&0) = %#v, want nil for FK IDs", got)
	}
}
