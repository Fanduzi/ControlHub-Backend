package pgsql

import (
	"fmt"
	"slices"
	"sync"
	"testing"
)

type dynamicResolver struct {
	mu   sync.RWMutex
	cols map[string][]string
}

func (r *dynamicResolver) Columns(schema, name string) ([]string, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	key := schema + "." + name
	if schema == "" {
		key = name
	}
	if cols, ok := r.cols[key]; ok {
		return slices.Clone(cols), nil
	}
	return nil, fmt.Errorf("%w: %s", ErrRelationNotFound, key)
}

func TestRewritePlanCacheInvalidatesOnDDLColumnChangeAndIsolatesMutations(t *testing.T) {
	defaultGuardCache.clear()
	defaultRewriteCache.clear()

	res := &dynamicResolver{cols: map[string][]string{"app.orders": {"id", "amount"}}}
	opts := PageOptions{Page: 1, PageSize: 25, MaxRows: 100}

	gr1, err := GuardPG("SELECT * FROM orders")
	if err != nil {
		t.Fatalf("GuardPG 1: %v", err)
	}
	rw1, _, err := RewriteFromGuardPaginated("SELECT * FROM orders", "app", gr1, res, opts)
	if err != nil {
		t.Fatalf("Rewrite 1: %v", err)
	}
	if !slices.Equal(rw1.Public, []string{"id", "amount"}) {
		t.Fatalf("Public 1 = %v, want [id amount]", rw1.Public)
	}

	// Mutating returned RewriteResult must not corrupt cached entry.
	rw1.Public[0] = "tampered"
	gr2, err := GuardPG("SELECT * FROM orders")
	if err != nil {
		t.Fatalf("GuardPG 2: %v", err)
	}
	rw2, _, err := RewriteFromGuardPaginated("SELECT * FROM orders", "app", gr2, res, opts)
	if err != nil {
		t.Fatalf("Rewrite 2: %v", err)
	}
	if !slices.Equal(rw2.Public, []string{"id", "amount"}) {
		t.Fatalf("Public 2 = %v, cache was polluted by caller mutation", rw2.Public)
	}

	// Simulate DDL adding a column: cache must detect drift and recompile!
	res.mu.Lock()
	res.cols["app.orders"] = []string{"id", "amount", "secret_col"}
	res.mu.Unlock()

	gr3, err := GuardPG("SELECT * FROM orders")
	if err != nil {
		t.Fatalf("GuardPG 3: %v", err)
	}
	rw3, _, err := RewriteFromGuardPaginated("SELECT * FROM orders", "app", gr3, res, opts)
	if err != nil {
		t.Fatalf("Rewrite 3: %v", err)
	}
	if !slices.Equal(rw3.Public, []string{"id", "amount", "secret_col"}) {
		t.Fatalf("Public 3 = %v, expected recompile after DDL column addition", rw3.Public)
	}
}

func TestLazyGuardPGConcurrentInit(t *testing.T) {
	defaultGuardCache.clear()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			stmt := fmt.Sprintf("SELECT %d AS n", n)
			if _, err := GuardPG(stmt); err != nil {
				t.Errorf("GuardPG(%q): %v", stmt, err)
			}
		}(i)
	}
	wg.Wait()
	if !IsInitialized() {
		t.Fatal("expected IsInitialized() to be true after GuardPG")
	}
}

func TestPrewarmAndConcurrentCachedRewrites(t *testing.T) {
	if err := Prewarm(4); err != nil {
		t.Fatalf("Prewarm(4): %v", err)
	}
	res := &dynamicResolver{cols: map[string][]string{"app.orders": {"id", "amount", "status"}}}
	opts := PageOptions{Page: 1, PageSize: 25, MaxRows: 100}

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				gr, err := GuardPG("SELECT id, amount FROM orders WHERE status = 'paid'")
				if err != nil {
					t.Errorf("GuardPG: %v", err)
					return
				}
				rw, _, err := RewriteFromGuardPaginated("SELECT id, amount FROM orders WHERE status = 'paid'", "app", gr, res, opts)
				if err != nil {
					t.Errorf("Rewrite: %v", err)
					return
				}
				if !slices.Equal(rw.Public, []string{"id", "amount"}) {
					t.Errorf("Public = %v", rw.Public)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func BenchmarkGuardAndRewrite_Cached(b *testing.B) {
	res := &dynamicResolver{cols: map[string][]string{"app.orders": {"id", "amount", "status"}}}
	opts := PageOptions{Page: 1, PageSize: 25, MaxRows: 100}
	stmt := "SELECT id, amount FROM orders WHERE status = 'paid'"
	gr, err := GuardPG(stmt)
	if err != nil {
		b.Fatal(err)
	}
	if _, _, err := RewriteFromGuardPaginated(stmt, "app", gr, res, opts); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			g, err := GuardPG(stmt)
			if err != nil {
				b.Fatal(err)
			}
			if _, _, err := RewriteFromGuardPaginated(stmt, "app", g, res, opts); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkGuardAndRewrite_Uncached(b *testing.B) {
	res := &dynamicResolver{cols: map[string][]string{"app.orders": {"id", "amount", "status"}}}
	opts := PageOptions{Page: 1, PageSize: 25, MaxRows: 100}
	stmt := "SELECT id, amount FROM orders WHERE status = 'paid'"
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		defaultGuardCache.clear()
		defaultRewriteCache.clear()
		g, err := GuardPG(stmt)
		if err != nil {
			b.Fatal(err)
		}
		if _, _, err := RewriteFromGuardPaginated(stmt, "app", g, res, opts); err != nil {
			b.Fatal(err)
		}
	}
}
