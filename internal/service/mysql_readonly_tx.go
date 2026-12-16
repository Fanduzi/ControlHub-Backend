package service

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/go-sql-driver/mysql"
)

// beginMySQLReadOnlyTx starts a READ ONLY transaction on MySQL-compatible
// target databases as defense in depth behind the read-only SQL guard and
// read-only target credentials.
//
// Default TiDB clusters (tidb_enable_noop_functions=OFF) reject
// "START TRANSACTION READ ONLY" with MySQL Error 1235 because TiDB treats
// transaction READ ONLY mode as a noop function. Only when the server returns
// that specific TiDB 1235 error do we fall back to a rollback-only transaction
// without READ ONLY; every other error fails closed.
func beginMySQLReadOnlyTx(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err == nil {
		return tx, nil
	}
	if !isTiDBNoopReadOnlyTxErr(err) {
		return nil, err
	}
	return db.BeginTx(ctx, nil)
}

func isTiDBNoopReadOnlyTxErr(err error) bool {
	var me *mysql.MySQLError
	if !errors.As(err, &me) || me == nil || me.Number != 1235 {
		return false
	}
	msg := strings.ToLower(me.Message)
	return strings.Contains(msg, "read only") && strings.Contains(msg, "tidb")
}
