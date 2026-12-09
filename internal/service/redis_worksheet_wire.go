package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
)

const (
	redisWorksheetValueLimit     = 1024
	redisCollectionScanMaxRounds = 4
	redisCollectionScanMaxFrames = 512
	redisSlowlogCommandMaxBytes  = 128
	redisSlowlogSkipMaxBytes     = 16384
)

type redisWorksheetWire struct {
	net.Conn
	reader *bufio.Reader
}

// dialRedisWorksheet opens the short-lived authenticated RESP2 connection
// shared by the fixed worksheet commands. The returned cleanup stops
// the cancellation watcher and closes the socket, in that order.
func dialRedisWorksheet(ctx context.Context, address, user, password string, config *tls.Config) (redisWorksheetWire, func(), error) {
	wire, stop, err := dialRedisWorksheetReusable(ctx, address, user, password, config)
	if err != nil {
		return redisWorksheetWire{}, nil, err
	}
	cleanup := func() {
		stop()
		_ = wire.Close()
	}
	return wire, cleanup, nil
}

// dialRedisWorksheetReusable opens an authenticated TLS RESP2 connection whose
// caller owns socket lifetime (either closing it or returning it to an idle
// pool after invoking stopWatcher and clearing the deadline).
func dialRedisWorksheetReusable(ctx context.Context, address, user, password string, config *tls.Config) (redisWorksheetWire, func(), error) {
	var dialer net.Dialer
	raw, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return redisWorksheetWire{}, nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	closeAll := func() {
		stop()
		_ = raw.Close()
	}
	deadline, _ := ctx.Deadline()
	if err := raw.SetDeadline(deadline); err != nil {
		closeAll()
		return redisWorksheetWire{}, nil, err
	}
	conn := tls.Client(raw, config)
	if err := conn.HandshakeContext(ctx); err != nil {
		closeAll()
		return redisWorksheetWire{}, nil, err
	}
	wire := redisWorksheetWire{Conn: conn, reader: bufio.NewReaderSize(conn, 2048)}
	if err := wire.expect("+OK", "AUTH", user, password); err != nil {
		closeAll()
		return redisWorksheetWire{}, nil, err
	}
	return wire, func() { stop() }, nil
}

// withRedisWire runs fn over either a pooled TLS RESP2 connection (when
// poolCache != nil) or a fresh connection. If a reused idle socket fails before
// delivering any RESP reply and ctx is still live, it discards the stale socket
// and retries once on a freshly dialed connection.
func withRedisWire[T any](
	ctx context.Context,
	poolCache *TargetPoolCache,
	address, user, password string,
	caPEM []byte,
	config *tls.Config,
	remote *model.QueryExecutionRemoteState,
	fn func(wire redisWorksheetWire) (result T, reusable bool, receivedAny bool, err error),
) (T, error) {
	var zero T
	if poolCache == nil {
		wire, cleanup, err := dialRedisWorksheet(ctx, address, user, password, config)
		if err != nil {
			return zero, err
		}
		defer cleanup()
		res, _, _, err := fn(wire)
		return res, err
	}
	var initialRemote model.QueryExecutionRemoteState
	if remote != nil {
		initialRemote = *remote
	}
	for attempt := 0; attempt < 2; attempt++ {
		forceFresh := attempt > 0
		wire, fromPool, release, err := poolCache.AcquireRedis(ctx, address, user, password, caPEM, config, forceFresh)
		if err != nil {
			return zero, err
		}
		res, reusable, receivedAny, runErr := fn(wire)
		release(reusable && runErr == nil && ctx.Err() == nil)
		if runErr == nil || !fromPool || receivedAny || ctx.Err() != nil {
			return res, runErr
		}
		if remote != nil {
			*remote = initialRemote
		}
	}
	return zero, ErrQueryBackendFailure
}

// This connection speaks only the RESP2 frames for the fixed GET transaction.
// Bounds are checked before allocating payloads, including on malformed replies.
func readRedisGET(ctx context.Context, address, user, password string, config *tls.Config, key string, remote *model.QueryExecutionRemoteState) (any, error) {
	return readRedisGETPooled(ctx, nil, address, user, password, nil, config, key, remote)
}

func readRedisGETPooled(ctx context.Context, poolCache *TargetPoolCache, address, user, password string, caPEM []byte, config *tls.Config, key string, remote *model.QueryExecutionRemoteState) (any, error) {
	return withRedisWire(ctx, poolCache, address, user, password, caPEM, config, remote, func(wire redisWorksheetWire) (any, bool, bool, error) {
		if err := wire.expect("+OK", "MULTI"); err != nil {
			return nil, false, false, err
		}
		if err := wire.expect("+QUEUED", "EXISTS", key); err != nil {
			return nil, false, true, err
		}
		// The inclusive upper offset probes one byte past the allowed value.
		if err := wire.expect("+QUEUED", "GETRANGE", key, "0", strconv.Itoa(redisWorksheetValueLimit)); err != nil {
			return nil, false, true, err
		}
		*remote = model.QueryExecutionRemoteUnknown
		if err := wire.expect("*2", "EXEC"); err != nil {
			return nil, false, true, err
		}
		val, err := wire.getReply(remote)
		return val, err == nil, true, err
	})
}

// This connection speaks only the RESP2 frames for the fixed HGET transaction.
// WATCH makes EXEC abort on any concurrent write after HSTRLEN, so an oversized
// field can never be transferred: the size probe runs outside MULTI and EXEC
// returns a nil array instead of executing the queued HGET.
func readRedisHGET(ctx context.Context, address, user, password string, config *tls.Config, key, field string, remote *model.QueryExecutionRemoteState) (any, error) {
	return readRedisHGETPooled(ctx, nil, address, user, password, nil, config, key, field, remote)
}

func readRedisHGETPooled(ctx context.Context, poolCache *TargetPoolCache, address, user, password string, caPEM []byte, config *tls.Config, key, field string, remote *model.QueryExecutionRemoteState) (any, error) {
	return withRedisWire(ctx, poolCache, address, user, password, caPEM, config, remote, func(wire redisWorksheetWire) (any, bool, bool, error) {
		// WATCH and HSTRLEN are real commands outside the transaction, so a
		// disconnect can no longer prove the server saw nothing.
		*remote = model.QueryExecutionRemoteUnknown
		if err := wire.expect("+OK", "WATCH", key); err != nil {
			return nil, false, false, err
		}
		if err := wire.send("HSTRLEN", key, field); err != nil {
			return nil, false, true, err
		}
		header, err := wire.line()
		if err != nil {
			return nil, false, true, err
		}
		switch {
		case strings.HasPrefix(header, "-WRONGTYPE "):
			*remote = model.QueryExecutionRemoteCompleted
			return nil, false, true, ErrQueryValidationFailed
		case strings.HasPrefix(header, "-NOPERM "):
			*remote = model.QueryExecutionRemoteCompleted
			return nil, false, true, ErrQueryNotAllowed
		}
		size, ok := strings.CutPrefix(header, ":")
		length, err := strconv.Atoi(size)
		if !ok || err != nil || length < 0 || strconv.Itoa(length) != size {
			return nil, false, true, ErrQueryBackendFailure
		}
		if length > redisWorksheetValueLimit {
			*remote = model.QueryExecutionRemoteCompleted
			return nil, false, true, ErrQueryResultTooLarge
		}
		if err := wire.expect("+OK", "MULTI"); err != nil {
			return nil, false, true, err
		}
		if err := wire.expect("+QUEUED", "HGET", key, field); err != nil {
			return nil, false, true, err
		}
		if err := wire.send("EXEC"); err != nil {
			return nil, false, true, err
		}
		reply, err := wire.line()
		if err != nil {
			return nil, false, true, err
		}
		switch reply {
		case "*-1":
			// A watched key changed since HSTRLEN: EXEC aborted and HGET never ran.
			*remote = model.QueryExecutionRemoteCompleted
			return nil, false, true, ErrQueryBackendFailure
		case "*1":
			val, err := wire.hgetReply(remote)
			return val, err == nil, true, err
		default:
			return nil, false, true, ErrQueryBackendFailure
		}
	})
}

// readRedisMetadata runs one static O(1) TYPE or TTL command after AUTH. No
// value payload is ever transferred — the reply is a status word or an
// integer line, both bounded by the shared line reader.
func readRedisMetadata(ctx context.Context, address, user, password string, config *tls.Config, command, key string, remote *model.QueryExecutionRemoteState) (any, error) {
	return readRedisMetadataPooled(ctx, nil, address, user, password, nil, config, command, key, remote)
}

func readRedisMetadataPooled(ctx context.Context, poolCache *TargetPoolCache, address, user, password string, caPEM []byte, config *tls.Config, command, key string, remote *model.QueryExecutionRemoteState) (any, error) {
	if command != "TYPE" && command != "TTL" {
		return nil, ErrQueryValidationFailed
	}
	return withRedisWire(ctx, poolCache, address, user, password, caPEM, config, remote, func(wire redisWorksheetWire) (any, bool, bool, error) {
		*remote = model.QueryExecutionRemoteUnknown
		if err := wire.send(command, key); err != nil {
			return nil, false, false, err
		}
		line, err := wire.line()
		if err != nil {
			return nil, false, false, err
		}
		val, err := redisMetadataReply(command, line, remote)
		return val, err == nil, true, err
	})
}

// redisMetadataReply decodes the single reply line of a TYPE or TTL command.
// TYPE accepts only the trusted built-in status words — module type names are
// not part of the contract. TTL returns the canonical decimal text verbatim
// so precision-unsafe values never pass through a JS number; -1 means no
// expiry, -2 a missing key. Anything else fails closed.
func redisMetadataReply(command, line string, remote *model.QueryExecutionRemoteState) (any, error) {
	if strings.HasPrefix(line, "-NOPERM ") {
		*remote = model.QueryExecutionRemoteCompleted
		return nil, ErrQueryNotAllowed
	}
	switch command {
	case "TYPE":
		switch line {
		case "+none", "+string", "+list", "+set", "+zset", "+hash", "+stream", "+array", "+gcra":
			*remote = model.QueryExecutionRemoteCompleted
			return line[1:], nil
		}
	case "TTL":
		if text, ok := strings.CutPrefix(line, ":"); ok {
			n, err := strconv.ParseInt(text, 10, 64)
			if err == nil && n >= -2 && strconv.FormatInt(n, 10) == text {
				*remote = model.QueryExecutionRemoteCompleted
				return text, nil
			}
		}
	}
	return nil, ErrQueryBackendFailure
}

func (w redisWorksheetWire) send(args ...string) error {
	var message bytes.Buffer
	fmt.Fprintf(&message, "*%d\r\n", len(args))
	for _, arg := range args {
		fmt.Fprintf(&message, "$%d\r\n%s\r\n", len(arg), arg)
	}
	_, err := w.Write(message.Bytes())
	return err
}

func (w redisWorksheetWire) expect(expected string, args ...string) error {
	if err := w.send(args...); err != nil {
		return err
	}
	line, err := w.line()
	if err != nil {
		return err
	}
	if strings.HasPrefix(line, "-NOPERM ") {
		return ErrQueryNotAllowed
	}
	if line != expected {
		return ErrQueryBackendFailure
	}
	return nil
}

func (w redisWorksheetWire) line() (string, error) {
	line, err := w.reader.ReadSlice('\n')
	if err != nil {
		return "", err
	}
	if !bytes.HasSuffix(line, []byte("\r\n")) {
		return "", ErrQueryBackendFailure
	}
	return string(line[:len(line)-2]), nil
}

func (w redisWorksheetWire) getReply(remote *model.QueryExecutionRemoteState) (any, error) {
	exists, err := w.line()
	if err != nil {
		return nil, err
	}
	if exists != ":0" && exists != ":1" {
		if strings.HasPrefix(exists, "-NOPERM ") {
			return nil, ErrQueryNotAllowed
		}
		return nil, ErrQueryBackendFailure
	}
	header, err := w.line()
	if err != nil {
		return nil, err
	}
	switch {
	case strings.HasPrefix(header, "-WRONGTYPE "):
		*remote = model.QueryExecutionRemoteCompleted
		return nil, ErrQueryValidationFailed
	case strings.HasPrefix(header, "-NOPERM "):
		*remote = model.QueryExecutionRemoteCompleted
		return nil, ErrQueryNotAllowed
	}
	size, ok := strings.CutPrefix(header, "$")
	length, err := strconv.Atoi(size)
	if !ok || err != nil || length < 0 || length > redisWorksheetValueLimit+1 || strconv.Itoa(length) != size {
		return nil, ErrQueryBackendFailure
	}
	payload := make([]byte, length+2)
	if _, err := io.ReadFull(w.reader, payload); err != nil {
		return nil, err
	}
	if !bytes.Equal(payload[length:], []byte("\r\n")) {
		return nil, ErrQueryBackendFailure
	}
	*remote = model.QueryExecutionRemoteCompleted
	if length > redisWorksheetValueLimit {
		return nil, ErrQueryResultTooLarge
	}
	if !utf8.Valid(payload[:length]) {
		return nil, ErrQueryValidationFailed
	}
	if exists == ":0" {
		if length > 0 {
			return nil, ErrQueryBackendFailure
		}
		return nil, nil
	}
	return string(payload[:length]), nil
}

// hgetReply reads the single EXEC array item of the fixed HGET transaction.
// The declared bulk length is checked against the bound before any payload
// byte is read or allocated.
func (w redisWorksheetWire) hgetReply(remote *model.QueryExecutionRemoteState) (any, error) {
	header, err := w.line()
	if err != nil {
		return nil, err
	}
	switch {
	case strings.HasPrefix(header, "-WRONGTYPE "):
		*remote = model.QueryExecutionRemoteCompleted
		return nil, ErrQueryValidationFailed
	case strings.HasPrefix(header, "-NOPERM "):
		*remote = model.QueryExecutionRemoteCompleted
		return nil, ErrQueryNotAllowed
	case header == "$-1":
		*remote = model.QueryExecutionRemoteCompleted
		return nil, nil
	}
	size, ok := strings.CutPrefix(header, "$")
	length, err := strconv.Atoi(size)
	if !ok || err != nil || length < 0 || length > redisWorksheetValueLimit || strconv.Itoa(length) != size {
		return nil, ErrQueryBackendFailure
	}
	payload := make([]byte, length+2)
	if _, err := io.ReadFull(w.reader, payload); err != nil {
		return nil, err
	}
	if !bytes.Equal(payload[length:], []byte("\r\n")) {
		return nil, ErrQueryBackendFailure
	}
	*remote = model.QueryExecutionRemoteCompleted
	if !utf8.Valid(payload[:length]) {
		return nil, ErrQueryValidationFailed
	}
	return string(payload[:length]), nil
}

type redisHashPair struct {
	field string
	value string
}

type redisHashScanResult struct {
	pairs     []redisHashPair
	truncated bool
}

type redisSetScanResult struct {
	members   []string
	truncated bool
}

type redisZSetEntry struct {
	member string
	score  string
}

type redisSlowlogEntry struct {
	id           string
	timestampUTC string
	durationUS   string
	commandName  string
}

func readRedisLRANGE(ctx context.Context, address, user, password string, config *tls.Config, key string, start, stop int64, remote *model.QueryExecutionRemoteState) ([]string, error) {
	return readRedisLRANGEPooled(ctx, nil, address, user, password, nil, config, key, start, stop, remote)
}

func readRedisLRANGEPooled(ctx context.Context, poolCache *TargetPoolCache, address, user, password string, caPEM []byte, config *tls.Config, key string, start, stop int64, remote *model.QueryExecutionRemoteState) ([]string, error) {
	if start < 0 || stop < start || stop-start >= redisCollectionMaxItems {
		return nil, ErrQueryValidationFailed
	}
	expectedMax := int(stop - start + 1)
	return withRedisWire(ctx, poolCache, address, user, password, caPEM, config, remote, func(wire redisWorksheetWire) ([]string, bool, bool, error) {
		*remote = model.QueryExecutionRemoteUnknown
		if err := wire.send("LRANGE", key, strconv.FormatInt(start, 10), strconv.FormatInt(stop, 10)); err != nil {
			return nil, false, false, err
		}
		n, received, err := wire.readArrayHeader(remote)
		if err != nil {
			return nil, false, received, err
		}
		if n > expectedMax {
			return nil, false, true, ErrQueryBackendFailure
		}
		items := make([]string, 0, n)
		for i := 0; i < n; i++ {
			val, err := wire.readBulkUTF8(redisWorksheetValueLimit, remote)
			if err != nil {
				return nil, false, true, err
			}
			items = append(items, val)
		}
		*remote = model.QueryExecutionRemoteCompleted
		return items, wire.reader.Buffered() == 0, true, nil
	})
}

func readRedisHGETALL(ctx context.Context, address, user, password string, config *tls.Config, key string, remote *model.QueryExecutionRemoteState) (redisHashScanResult, error) {
	return readRedisHGETALLPooled(ctx, nil, address, user, password, nil, config, key, remote)
}

// readRedisHGETALLPooled implements HGETALL via bounded HSCAN iterations (max 4
// rounds, hard cap 50 pairs, 1 KiB per-cell bound) and never issues raw HGETALL.
func readRedisHGETALLPooled(ctx context.Context, poolCache *TargetPoolCache, address, user, password string, caPEM []byte, config *tls.Config, key string, remote *model.QueryExecutionRemoteState) (redisHashScanResult, error) {
	return withRedisWire(ctx, poolCache, address, user, password, caPEM, config, remote, func(wire redisWorksheetWire) (redisHashScanResult, bool, bool, error) {
		*remote = model.QueryExecutionRemoteUnknown
		cursor := "0"
		seen := make(map[string]struct{}, redisCollectionMaxItems)
		pairs := make([]redisHashPair, 0, redisCollectionMaxItems)
		truncated := false
		stoppedMidReply := false
		receivedAny := false

		for round := 0; round < redisCollectionScanMaxRounds; round++ {
			if err := wire.send("HSCAN", key, cursor, "COUNT", strconv.Itoa(redisCollectionMaxItems)); err != nil {
				return redisHashScanResult{}, false, receivedAny, err
			}
			outerLen, received, err := wire.readArrayHeader(remote)
			if received {
				receivedAny = true
			}
			if err != nil {
				return redisHashScanResult{}, false, receivedAny, err
			}
			if outerLen != 2 {
				return redisHashScanResult{}, false, true, ErrQueryBackendFailure
			}
			nextCursor, err := wire.readBulkUTF8(20, remote)
			if err != nil {
				return redisHashScanResult{}, false, true, ErrQueryBackendFailure
			}
			cursorVal, err := strconv.ParseUint(nextCursor, 10, 64)
			if err != nil || strconv.FormatUint(cursorVal, 10) != nextCursor {
				return redisHashScanResult{}, false, true, ErrQueryBackendFailure
			}
			n, _, err := wire.readArrayHeader(remote)
			if err != nil {
				return redisHashScanResult{}, false, true, err
			}
			if n%2 != 0 {
				return redisHashScanResult{}, false, true, ErrQueryBackendFailure
			}
			for i := 0; i < n; i += 2 {
				if i >= redisCollectionScanMaxFrames || len(pairs) >= redisCollectionMaxItems {
					truncated = true
					stoppedMidReply = true
					break
				}
				field, err := wire.readBulkUTF8(redisWorksheetValueLimit, remote)
				if err != nil {
					return redisHashScanResult{}, false, true, err
				}
				val, err := wire.readBulkUTF8(redisWorksheetValueLimit, remote)
				if err != nil {
					return redisHashScanResult{}, false, true, err
				}
				if _, dup := seen[field]; !dup {
					seen[field] = struct{}{}
					pairs = append(pairs, redisHashPair{field: field, value: val})
				}
			}
			cursor = nextCursor
			if stoppedMidReply || cursor == "0" {
				break
			}
		}
		truncated = truncated || cursor != "0"
		slices.SortFunc(pairs, func(a, b redisHashPair) int { return strings.Compare(a.field, b.field) })
		*remote = model.QueryExecutionRemoteCompleted
		reusable := !stoppedMidReply && wire.reader.Buffered() == 0
		return redisHashScanResult{pairs: pairs, truncated: truncated}, reusable, true, nil
	})
}

func readRedisSMEMBERS(ctx context.Context, address, user, password string, config *tls.Config, key string, remote *model.QueryExecutionRemoteState) (redisSetScanResult, error) {
	return readRedisSMEMBERSPooled(ctx, nil, address, user, password, nil, config, key, remote)
}

// readRedisSMEMBERSPooled implements SMEMBERS via bounded SSCAN iterations
// (max 4 rounds, hard cap 50 members, 1 KiB bound) and never issues raw SMEMBERS.
func readRedisSMEMBERSPooled(ctx context.Context, poolCache *TargetPoolCache, address, user, password string, caPEM []byte, config *tls.Config, key string, remote *model.QueryExecutionRemoteState) (redisSetScanResult, error) {
	return withRedisWire(ctx, poolCache, address, user, password, caPEM, config, remote, func(wire redisWorksheetWire) (redisSetScanResult, bool, bool, error) {
		*remote = model.QueryExecutionRemoteUnknown
		cursor := "0"
		seen := make(map[string]struct{}, redisCollectionMaxItems)
		members := make([]string, 0, redisCollectionMaxItems)
		truncated := false
		stoppedMidReply := false
		receivedAny := false

		for round := 0; round < redisCollectionScanMaxRounds; round++ {
			if err := wire.send("SSCAN", key, cursor, "COUNT", strconv.Itoa(redisCollectionMaxItems)); err != nil {
				return redisSetScanResult{}, false, receivedAny, err
			}
			outerLen, received, err := wire.readArrayHeader(remote)
			if received {
				receivedAny = true
			}
			if err != nil {
				return redisSetScanResult{}, false, receivedAny, err
			}
			if outerLen != 2 {
				return redisSetScanResult{}, false, true, ErrQueryBackendFailure
			}
			nextCursor, err := wire.readBulkUTF8(20, remote)
			if err != nil {
				return redisSetScanResult{}, false, true, ErrQueryBackendFailure
			}
			cursorVal, err := strconv.ParseUint(nextCursor, 10, 64)
			if err != nil || strconv.FormatUint(cursorVal, 10) != nextCursor {
				return redisSetScanResult{}, false, true, ErrQueryBackendFailure
			}
			n, _, err := wire.readArrayHeader(remote)
			if err != nil {
				return redisSetScanResult{}, false, true, err
			}
			for i := 0; i < n; i++ {
				if i >= redisCollectionScanMaxFrames || len(members) >= redisCollectionMaxItems {
					truncated = true
					stoppedMidReply = true
					break
				}
				member, err := wire.readBulkUTF8(redisWorksheetValueLimit, remote)
				if err != nil {
					return redisSetScanResult{}, false, true, err
				}
				if _, dup := seen[member]; !dup {
					seen[member] = struct{}{}
					members = append(members, member)
				}
			}
			cursor = nextCursor
			if stoppedMidReply || cursor == "0" {
				break
			}
		}
		truncated = truncated || cursor != "0"
		slices.Sort(members)
		*remote = model.QueryExecutionRemoteCompleted
		reusable := !stoppedMidReply && wire.reader.Buffered() == 0
		return redisSetScanResult{members: members, truncated: truncated}, reusable, true, nil
	})
}

func readRedisZRANGE(ctx context.Context, address, user, password string, config *tls.Config, key string, start, stop int64, withScores bool, remote *model.QueryExecutionRemoteState) ([]redisZSetEntry, error) {
	return readRedisZRANGEPooled(ctx, nil, address, user, password, nil, config, key, start, stop, withScores, remote)
}

func readRedisZRANGEPooled(ctx context.Context, poolCache *TargetPoolCache, address, user, password string, caPEM []byte, config *tls.Config, key string, start, stop int64, withScores bool, remote *model.QueryExecutionRemoteState) ([]redisZSetEntry, error) {
	if start < 0 || stop < start || stop-start >= redisCollectionMaxItems {
		return nil, ErrQueryValidationFailed
	}
	expectedMax := int(stop - start + 1)
	if withScores {
		expectedMax *= 2
	}
	return withRedisWire(ctx, poolCache, address, user, password, caPEM, config, remote, func(wire redisWorksheetWire) ([]redisZSetEntry, bool, bool, error) {
		*remote = model.QueryExecutionRemoteUnknown
		args := []string{"ZRANGE", key, strconv.FormatInt(start, 10), strconv.FormatInt(stop, 10)}
		if withScores {
			args = append(args, "WITHSCORES")
		}
		if err := wire.send(args...); err != nil {
			return nil, false, false, err
		}
		n, received, err := wire.readArrayHeader(remote)
		if err != nil {
			return nil, false, received, err
		}
		if n > expectedMax || (withScores && n%2 != 0) {
			return nil, false, true, ErrQueryBackendFailure
		}
		if !withScores {
			entries := make([]redisZSetEntry, 0, n)
			for i := 0; i < n; i++ {
				member, err := wire.readBulkUTF8(redisWorksheetValueLimit, remote)
				if err != nil {
					return nil, false, true, err
				}
				entries = append(entries, redisZSetEntry{member: member})
			}
			*remote = model.QueryExecutionRemoteCompleted
			return entries, wire.reader.Buffered() == 0, true, nil
		}
		entries := make([]redisZSetEntry, 0, n/2)
		for i := 0; i < n; i += 2 {
			member, err := wire.readBulkUTF8(redisWorksheetValueLimit, remote)
			if err != nil {
				return nil, false, true, err
			}
			score, err := wire.readBulkUTF8(redisWorksheetValueLimit, remote)
			if err != nil {
				return nil, false, true, err
			}
			entries = append(entries, redisZSetEntry{member: member, score: score})
		}
		*remote = model.QueryExecutionRemoteCompleted
		return entries, wire.reader.Buffered() == 0, true, nil
	})
}

func readRedisSLOWLOG(ctx context.Context, address, user, password string, config *tls.Config, count int, remote *model.QueryExecutionRemoteState) ([]redisSlowlogEntry, error) {
	return readRedisSLOWLOGPooled(ctx, nil, address, user, password, nil, config, count, remote)
}

// readRedisSLOWLOGPooled runs SLOWLOG GET <count> and strips every command
// argument, key, and client identifier on the wire so only id, timestamp_utc,
// duration_us, and the uppercase command name are retained.
func readRedisSLOWLOGPooled(ctx context.Context, poolCache *TargetPoolCache, address, user, password string, caPEM []byte, config *tls.Config, count int, remote *model.QueryExecutionRemoteState) ([]redisSlowlogEntry, error) {
	if count < 1 || count > redisSlowlogMaxCount {
		return nil, ErrQueryValidationFailed
	}
	return withRedisWire(ctx, poolCache, address, user, password, caPEM, config, remote, func(wire redisWorksheetWire) ([]redisSlowlogEntry, bool, bool, error) {
		*remote = model.QueryExecutionRemoteUnknown
		if err := wire.send("SLOWLOG", "GET", strconv.Itoa(count)); err != nil {
			return nil, false, false, err
		}
		n, received, err := wire.readArrayHeader(remote)
		if err != nil {
			return nil, false, received, err
		}
		if n > count {
			return nil, false, true, ErrQueryBackendFailure
		}
		entries := make([]redisSlowlogEntry, 0, n)
		for i := 0; i < n; i++ {
			fieldCount, _, err := wire.readArrayHeader(remote)
			if err != nil {
				return nil, false, true, err
			}
			if fieldCount < 4 || fieldCount > 8 {
				return nil, false, true, ErrQueryBackendFailure
			}
			idVal, idText, err := wire.readCanonicalInt64(remote)
			if err != nil || idVal < 0 {
				return nil, false, true, ErrQueryBackendFailure
			}
			tsVal, _, err := wire.readCanonicalInt64(remote)
			if err != nil || tsVal < 0 {
				return nil, false, true, ErrQueryBackendFailure
			}
			durVal, durText, err := wire.readCanonicalInt64(remote)
			if err != nil || durVal < 0 {
				return nil, false, true, ErrQueryBackendFailure
			}
			argc, _, err := wire.readArrayHeader(remote)
			if err != nil || argc < 0 || argc > 64 {
				return nil, false, true, ErrQueryBackendFailure
			}
			cmdName := ""
			for j := 0; j < argc; j++ {
				if j == 0 {
					rawCmd, err := wire.readBulkUTF8(redisSlowlogCommandMaxBytes, remote)
					if err != nil {
						return nil, false, true, ErrQueryBackendFailure
					}
					if tokens := strings.Fields(rawCmd); len(tokens) > 0 {
						cmdName = strings.ToUpper(tokens[0])
					}
				} else {
					if err := wire.skipRESP2Scalar(redisSlowlogSkipMaxBytes); err != nil {
						return nil, false, true, ErrQueryBackendFailure
					}
				}
			}
			for j := 4; j < fieldCount; j++ {
				if err := wire.skipRESP2Scalar(redisSlowlogSkipMaxBytes); err != nil {
					return nil, false, true, ErrQueryBackendFailure
				}
			}
			entries = append(entries, redisSlowlogEntry{
				id:           idText,
				timestampUTC: time.Unix(tsVal, 0).UTC().Format(time.RFC3339),
				durationUS:   durText,
				commandName:  cmdName,
			})
		}
		*remote = model.QueryExecutionRemoteCompleted
		return entries, wire.reader.Buffered() == 0, true, nil
	})
}

func (w redisWorksheetWire) readArrayHeader(remote *model.QueryExecutionRemoteState) (int, bool, error) {
	line, err := w.line()
	if err != nil {
		return 0, false, err
	}
	switch {
	case strings.HasPrefix(line, "-WRONGTYPE "):
		*remote = model.QueryExecutionRemoteCompleted
		return 0, true, ErrQueryValidationFailed
	case strings.HasPrefix(line, "-NOPERM "):
		*remote = model.QueryExecutionRemoteCompleted
		return 0, true, ErrQueryNotAllowed
	}
	size, ok := strings.CutPrefix(line, "*")
	if !ok {
		return 0, true, ErrQueryBackendFailure
	}
	n, err := strconv.Atoi(size)
	if err != nil || n < 0 || strconv.Itoa(n) != size {
		return 0, true, ErrQueryBackendFailure
	}
	return n, true, nil
}

func (w redisWorksheetWire) readBulkUTF8(maxBytes int, remote *model.QueryExecutionRemoteState) (string, error) {
	header, err := w.line()
	if err != nil {
		return "", err
	}
	switch {
	case strings.HasPrefix(header, "-WRONGTYPE "):
		*remote = model.QueryExecutionRemoteCompleted
		return "", ErrQueryValidationFailed
	case strings.HasPrefix(header, "-NOPERM "):
		*remote = model.QueryExecutionRemoteCompleted
		return "", ErrQueryNotAllowed
	}
	size, ok := strings.CutPrefix(header, "$")
	if !ok {
		return "", ErrQueryBackendFailure
	}
	length, err := strconv.Atoi(size)
	if err != nil || length < 0 || strconv.Itoa(length) != size {
		return "", ErrQueryBackendFailure
	}
	if length > maxBytes {
		*remote = model.QueryExecutionRemoteCompleted
		return "", ErrQueryResultTooLarge
	}
	payload := make([]byte, length+2)
	if _, err := io.ReadFull(w.reader, payload); err != nil {
		return "", err
	}
	if !bytes.Equal(payload[length:], []byte("\r\n")) {
		return "", ErrQueryBackendFailure
	}
	if !utf8.Valid(payload[:length]) {
		*remote = model.QueryExecutionRemoteCompleted
		return "", ErrQueryValidationFailed
	}
	return string(payload[:length]), nil
}

func (w redisWorksheetWire) readCanonicalInt64(remote *model.QueryExecutionRemoteState) (int64, string, error) {
	line, err := w.line()
	if err != nil {
		return 0, "", err
	}
	if strings.HasPrefix(line, "-NOPERM ") {
		*remote = model.QueryExecutionRemoteCompleted
		return 0, "", ErrQueryNotAllowed
	}
	text, ok := strings.CutPrefix(line, ":")
	if !ok {
		return 0, "", ErrQueryBackendFailure
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || strconv.FormatInt(n, 10) != text {
		return 0, "", ErrQueryBackendFailure
	}
	return n, text, nil
}

// skipRESP2Scalar discards one scalar RESP2 frame (bulk string, nil bulk,
// integer, or simple string) up to maxBytes without retaining its bytes.
func (w redisWorksheetWire) skipRESP2Scalar(maxBytes int) error {
	header, err := w.line()
	if err != nil {
		return err
	}
	if header == "$-1" {
		return nil
	}
	if len(header) > 0 && (header[0] == ':' || header[0] == '+') {
		return nil
	}
	size, ok := strings.CutPrefix(header, "$")
	if !ok {
		return ErrQueryBackendFailure
	}
	length, err := strconv.Atoi(size)
	if err != nil || length < 0 || length > maxBytes || strconv.Itoa(length) != size {
		return ErrQueryBackendFailure
	}
	if _, err := io.CopyN(io.Discard, w.reader, int64(length)); err != nil {
		return err
	}
	var crlf [2]byte
	if _, err := io.ReadFull(w.reader, crlf[:]); err != nil || crlf != [2]byte{'\r', '\n'} {
		return ErrQueryBackendFailure
	}
	return nil
}
