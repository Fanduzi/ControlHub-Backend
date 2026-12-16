package service

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-sql-driver/mysql"
)

type roFallbackDriverState struct {
	mu          sync.Mutex
	beginCalls  []driver.TxOptions
	firstErr    error
	fallbackErr error
}

type roFallbackDriver struct {
	state *roFallbackDriverState
}

func (d *roFallbackDriver) Open(string) (driver.Conn, error) {
	return &roFallbackConn{state: d.state}, nil
}

type roFallbackConn struct {
	state *roFallbackDriverState
}

func (c *roFallbackConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *roFallbackConn) Close() error                        { return nil }
func (c *roFallbackConn) Begin() (driver.Tx, error)           { return nil, errors.New("BeginTx expected") }
func (c *roFallbackConn) BeginTx(_ context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	c.state.beginCalls = append(c.state.beginCalls, opts)
	if len(c.state.beginCalls) == 1 && c.state.firstErr != nil {
		return nil, c.state.firstErr
	}
	if len(c.state.beginCalls) == 2 && c.state.fallbackErr != nil {
		return nil, c.state.fallbackErr
	}
	return roFallbackTx{}, nil
}

type roFallbackTx struct{}

func (roFallbackTx) Commit() error   { return nil }
func (roFallbackTx) Rollback() error { return nil }

var roFallbackDriverSeq atomic.Uint64

func openROFallbackDB(t *testing.T, state *roFallbackDriverState) *sql.DB {
	t.Helper()
	name := fmt.Sprintf("ro_fallback_test_%d", roFallbackDriverSeq.Add(1))
	sql.Register(name, &roFallbackDriver{state: state})
	db, err := sql.Open(name, "")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestBeginMySQLReadOnlyTx(t *testing.T) {
	t.Run("succeeds directly with ReadOnly true on MySQL/MariaDB", func(t *testing.T) {
		state := &roFallbackDriverState{}
		db := openROFallbackDB(t, state)
		tx, err := beginMySQLReadOnlyTx(context.Background(), db)
		if err != nil {
			t.Fatalf("beginMySQLReadOnlyTx: %v", err)
		}
		_ = tx.Rollback()
		if len(state.beginCalls) != 1 || !state.beginCalls[0].ReadOnly {
			t.Fatalf("expected single ReadOnly=true BeginTx, got %+v", state.beginCalls)
		}
	})

	t.Run("falls back ONLY on TiDB Error 1235 noop READ ONLY", func(t *testing.T) {
		state := &roFallbackDriverState{
			firstErr: &mysql.MySQLError{
				Number:  1235,
				Message: "function READ ONLY has only noop implementation in tidb now, use tidb_enable_noop_functions to enable these functions",
			},
		}
		db := openROFallbackDB(t, state)
		tx, err := beginMySQLReadOnlyTx(context.Background(), db)
		if err != nil {
			t.Fatalf("expected TiDB fallback to succeed, got %v", err)
		}
		_ = tx.Rollback()
		if len(state.beginCalls) != 2 || !state.beginCalls[0].ReadOnly || state.beginCalls[1].ReadOnly {
			t.Fatalf("expected [ReadOnly:true, ReadOnly:false], got %+v", state.beginCalls)
		}
	})

	t.Run("fails closed on non-TiDB errors and unrelated 1235 errors", func(t *testing.T) {
		cases := []error{
			errors.New("connection refused"),
			&mysql.MySQLError{Number: 1235, Message: "This version of MySQL doesn't yet support 'foo'"},
			&mysql.MySQLError{Number: 1290, Message: "The MySQL server is running with --read-only"},
		}
		for _, wantErr := range cases {
			state := &roFallbackDriverState{firstErr: wantErr}
			db := openROFallbackDB(t, state)
			tx, err := beginMySQLReadOnlyTx(context.Background(), db)
			if err == nil {
				_ = tx.Rollback()
				t.Fatalf("expected error %v to fail closed, but fallback succeeded", wantErr)
			}
			if len(state.beginCalls) != 1 {
				t.Fatalf("expected no fallback for %v, got %d BeginTx calls", wantErr, len(state.beginCalls))
			}
		}
	})
}
