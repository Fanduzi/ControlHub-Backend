package service

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

// Fast executions do not open an observer connection. At most four slow
// attempts per process spend one read each, using their existing credential.
const pgLockSampleDelay = 150 * time.Millisecond

var pgLockObservers = make(chan struct{}, 4)

// stop must run before the execution connection is released or reused.
func startPGLockSample(ctx context.Context, config *pgx.ConnConfig, pid int32, start time.Time) (stop func() *model.PGLockWait) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan *model.PGLockWait, 1)
	timer := time.AfterFunc(pgLockSampleDelay, func() {
		select {
		case pgLockObservers <- struct{}{}:
			defer func() { <-pgLockObservers }()
		default:
			done <- nil
			return
		}
		probe, end := context.WithTimeout(ctx, 750*time.Millisecond)
		defer end()
		done <- samplePGLockWait(probe, config, pid, start)
	})
	return func() *model.PGLockWait {
		cancel()
		if timer.Stop() {
			return nil
		}
		return <-done
	}
}

func samplePGLockWait(ctx context.Context, config *pgx.ConnConfig, pid int32, start time.Time) *model.PGLockWait {
	conn, err := pgx.ConnectConfig(ctx, config.Copy())
	if err != nil {
		return nil
	}
	defer conn.Close(ctx)
	version, err := readPGServerVersionNum(ctx, conn)
	if err != nil || !pgServerVersionSupported(version) {
		return nil
	}
	var sample model.PGLockWait
	err = conn.QueryRow(ctx, `SELECT pg_catalog.clock_timestamp(),
		(SELECT count(DISTINCT b.pid) FROM pg_catalog.unnest(pg_catalog.pg_blocking_pids(a.pid)) AS b(pid) WHERE b.pid > 0)
		FROM pg_catalog.pg_stat_activity AS a
		WHERE a.pid=$1 AND a.backend_start=$2 AND a.datname=pg_catalog.current_database()
		  AND a.usename=current_user AND a.state='active' AND a.wait_event_type='Lock'`, pid, start).
		Scan(&sample.ObservedAt, &sample.BlockingSessions)
	if err != nil {
		return nil
	}
	sample.ObservedAt = sample.ObservedAt.UTC()
	return &sample
}
