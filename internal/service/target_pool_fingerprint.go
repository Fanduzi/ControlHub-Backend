package service

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"sort"

	"github.com/jackc/pgx/v5"
)

func writeHashBytes(h *sha256HashWriter, b []byte) {
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(b)))
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write(b)
}

func writeHashString(h *sha256HashWriter, s string) {
	writeHashBytes(h, []byte(s))
}

func writeHashUint64(h *sha256HashWriter, v uint64) {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], v)
	_, _ = h.Write(buf[:])
}

type sha256HashWriter struct {
	sum interface {
		Write([]byte) (int, error)
		Sum([]byte) []byte
	}
}

func (w *sha256HashWriter) Write(p []byte) (int, error) {
	return w.sum.Write(p)
}

func newHashWriter(tag string) *sha256HashWriter {
	w := &sha256HashWriter{sum: sha256.New()}
	writeHashString(w, tag)
	return w
}

func (w *sha256HashWriter) finalize() [32]byte {
	var out [32]byte
	copy(out[:], w.sum.Sum(nil))
	return out
}

func mysqlPoolFingerprint(dsn string) [32]byte {
	w := newHashWriter("mysql")
	writeHashString(w, dsn)
	return w.finalize()
}

func writeTLSFingerprint(w *sha256HashWriter, cfg *tls.Config) {
	if cfg == nil {
		writeHashUint64(w, 0)
		return
	}
	writeHashUint64(w, 1)
	writeHashString(w, cfg.ServerName)
	if cfg.InsecureSkipVerify {
		writeHashUint64(w, 1)
	} else {
		writeHashUint64(w, 0)
	}
	writeHashUint64(w, uint64(cfg.MinVersion))
	writeHashUint64(w, uint64(cfg.MaxVersion))
	if cfg.RootCAs != nil {
		writeHashUint64(w, 1)
	} else {
		writeHashUint64(w, 0)
	}
	if cfg.VerifyPeerCertificate != nil {
		writeHashUint64(w, 1)
	} else {
		writeHashUint64(w, 0)
	}
}

func pgPoolFingerprint(cfg *pgx.ConnConfig) [32]byte {
	w := newHashWriter("pg")
	writeHashString(w, cfg.ConnString())
	writeHashString(w, cfg.Host)
	writeHashUint64(w, uint64(cfg.Port))
	writeHashString(w, cfg.Database)
	writeHashString(w, cfg.User)
	writeHashString(w, cfg.Password)
	writeHashUint64(w, uint64(cfg.ConnectTimeout))
	writeTLSFingerprint(w, cfg.TLSConfig)

	keys := make([]string, 0, len(cfg.RuntimeParams))
	for k := range cfg.RuntimeParams {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	writeHashUint64(w, uint64(len(keys)))
	for _, k := range keys {
		writeHashString(w, k)
		writeHashString(w, cfg.RuntimeParams[k])
	}

	writeHashUint64(w, uint64(len(cfg.Fallbacks)))
	for _, fb := range cfg.Fallbacks {
		if fb == nil {
			writeHashUint64(w, 0)
			continue
		}
		writeHashUint64(w, 1)
		writeHashString(w, fb.Host)
		writeHashUint64(w, uint64(fb.Port))
		writeTLSFingerprint(w, fb.TLSConfig)
	}
	return w.finalize()
}

func clickHousePoolFingerprint(addr, database, user, password, serverName string, caPEM []byte) [32]byte {
	w := newHashWriter("clickhouse")
	writeHashString(w, addr)
	writeHashString(w, database)
	writeHashString(w, user)
	writeHashString(w, password)
	writeHashString(w, serverName)
	writeHashBytes(w, caPEM)
	return w.finalize()
}

func redisPoolFingerprint(addr, user, password, serverName string, caPEM []byte) [32]byte {
	w := newHashWriter("redis")
	writeHashString(w, addr)
	writeHashString(w, user)
	writeHashString(w, password)
	writeHashString(w, serverName)
	writeHashBytes(w, caPEM)
	return w.finalize()
}

func mongoPoolFingerprint(addr, database, user, password, authSource, serverName string, caPEM []byte) [32]byte {
	w := newHashWriter("mongo")
	writeHashString(w, addr)
	writeHashString(w, database)
	writeHashString(w, user)
	writeHashString(w, password)
	writeHashString(w, authSource)
	writeHashString(w, serverName)
	writeHashBytes(w, caPEM)
	return w.finalize()
}
