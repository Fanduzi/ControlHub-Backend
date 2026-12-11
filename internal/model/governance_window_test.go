package model

import "testing"

func TestFreezeBlocksScopeFailClosedMatrix(t *testing.T) {
	u := func(v uint64) *uint64 { return &v }

	cases := []struct {
		name   string
		window ScopeTuple
		target ScopeTuple
		want   bool
	}{
		{
			name:   "global freeze blocks scoped prod change",
			window: ScopeTuple{},
			target: ScopeTuple{EnvironmentID: u(1), OwnerID: u(10), TeamID: u(5), ResourceID: u(99)},
			want:   true,
		},
		{
			name:   "prod freeze blocks global nil-env change (fail-closed W1-P0-4)",
			window: ScopeTuple{EnvironmentID: u(1)},
			target: ScopeTuple{},
			want:   true,
		},
		{
			name:   "prod freeze blocks matching prod team change",
			window: ScopeTuple{EnvironmentID: u(1)},
			target: ScopeTuple{EnvironmentID: u(1), TeamID: u(5)},
			want:   true,
		},
		{
			name:   "staging freeze does NOT block prod change",
			window: ScopeTuple{EnvironmentID: u(2)},
			target: ScopeTuple{EnvironmentID: u(1), TeamID: u(5)},
			want:   false,
		},
		{
			name:   "resource R1 freeze does NOT block resource R2 change in same env",
			window: ScopeTuple{EnvironmentID: u(1), ResourceID: u(100)},
			target: ScopeTuple{EnvironmentID: u(1), ResourceID: u(200)},
			want:   false,
		},
		{
			name:   "resource R1 freeze blocks broad env change with nil resource",
			window: ScopeTuple{EnvironmentID: u(1), ResourceID: u(100)},
			target: ScopeTuple{EnvironmentID: u(1)},
			want:   true,
		},
		{
			name:   "team A freeze does NOT block team B change",
			window: ScopeTuple{TeamID: u(10)},
			target: ScopeTuple{TeamID: u(20)},
			want:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := FreezeBlocksScope(tc.window, tc.target); got != tc.want {
				t.Fatalf("FreezeBlocksScope(%+v, %+v) = %t, want %t", tc.window, tc.target, got, tc.want)
			}
		})
	}
}
