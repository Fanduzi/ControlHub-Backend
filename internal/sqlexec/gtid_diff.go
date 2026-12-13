package sqlexec

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

type gtidInterval struct {
	start uint64
	end   uint64
}

// ComputeExecutedGTIDDiff computes the exact GTIDs executed between preGTID and
// postGTID (postGTID \ preGTID) for both MySQL/Percona UUID interval sets and
// MariaDB domain-server-seq position lists, ready to pass to binlogviz
// --include-gtids.
func ComputeExecutedGTIDDiff(flavor, preGTID, postGTID string) ([]string, error) {
	post := strings.TrimSpace(postGTID)
	pre := strings.TrimSpace(preGTID)
	if post == "" {
		return nil, nil
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(flavor)), "mariadb") || isMariaDBGTIDFormat(post) {
		return computeMariaDBGTIDDiff(pre, post)
	}
	return computeMySQLGTIDDiff(pre, post)
}

func isMariaDBGTIDFormat(raw string) bool {
	parts := strings.Split(strings.TrimSpace(raw), ",")
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.Contains(p, ":") {
			return false
		}
		segs := strings.Split(p, "-")
		if len(segs) == 3 {
			return true
		}
	}
	return false
}

func computeMySQLGTIDDiff(preRaw, postRaw string) ([]string, error) {
	preSet, err := parseMySQLGTIDSet(preRaw)
	if err != nil {
		return nil, fmt.Errorf("parse pre-execution MySQL GTID set: %w", err)
	}
	postSet, err := parseMySQLGTIDSet(postRaw)
	if err != nil {
		return nil, fmt.Errorf("parse post-execution MySQL GTID set: %w", err)
	}

	uuids := make([]string, 0, len(postSet))
	for uuid := range postSet {
		uuids = append(uuids, uuid)
	}
	sort.Strings(uuids)

	var out []string
	for _, uuid := range uuids {
		diff := subtractIntervals(postSet[uuid], preSet[uuid])
		if len(diff) == 0 {
			continue
		}
		var b strings.Builder
		b.WriteString(uuid)
		for _, iv := range diff {
			b.WriteByte(':')
			if iv.start == iv.end {
				b.WriteString(strconv.FormatUint(iv.start, 10))
			} else {
				b.WriteString(strconv.FormatUint(iv.start, 10))
				b.WriteByte('-')
				b.WriteString(strconv.FormatUint(iv.end, 10))
			}
		}
		out = append(out, b.String())
	}
	return out, nil
}

func parseMySQLGTIDSet(raw string) (map[string][]gtidInterval, error) {
	out := make(map[string][]gtidInterval)
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return out, nil
	}
	entries := strings.Split(trimmed, ",")
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		parts := strings.Split(entry, ":")
		if len(parts) < 2 {
			return nil, fmt.Errorf("malformed GTID entry %q", entry)
		}
		uuid := strings.ToLower(strings.TrimSpace(parts[0]))
		if uuid == "" {
			return nil, fmt.Errorf("empty GTID UUID in %q", entry)
		}
		for _, rng := range parts[1:] {
			rng = strings.TrimSpace(rng)
			if rng == "" {
				continue
			}
			var start, end uint64
			if dash := strings.IndexByte(rng, '-'); dash >= 0 {
				s, err1 := strconv.ParseUint(strings.TrimSpace(rng[:dash]), 10, 64)
				e, err2 := strconv.ParseUint(strings.TrimSpace(rng[dash+1:]), 10, 64)
				if err1 != nil || err2 != nil || s == 0 || e < s {
					return nil, fmt.Errorf("invalid GTID interval %q", rng)
				}
				start, end = s, e
			} else {
				v, err := strconv.ParseUint(rng, 10, 64)
				if err != nil || v == 0 {
					return nil, fmt.Errorf("invalid GTID number %q", rng)
				}
				start, end = v, v
			}
			out[uuid] = append(out[uuid], gtidInterval{start: start, end: end})
		}
	}
	for uuid, ivs := range out {
		out[uuid] = normalizeIntervals(ivs)
	}
	return out, nil
}

func normalizeIntervals(ivs []gtidInterval) []gtidInterval {
	if len(ivs) <= 1 {
		return ivs
	}
	sort.Slice(ivs, func(i, j int) bool {
		if ivs[i].start != ivs[j].start {
			return ivs[i].start < ivs[j].start
		}
		return ivs[i].end < ivs[j].end
	})
	merged := make([]gtidInterval, 0, len(ivs))
	cur := ivs[0]
	for _, next := range ivs[1:] {
		if next.start <= cur.end+1 {
			if next.end > cur.end {
				cur.end = next.end
			}
			continue
		}
		merged = append(merged, cur)
		cur = next
	}
	merged = append(merged, cur)
	return merged
}

func subtractIntervals(post, pre []gtidInterval) []gtidInterval {
	if len(post) == 0 {
		return nil
	}
	if len(pre) == 0 {
		return normalizeIntervals(append([]gtidInterval(nil), post...))
	}
	cur := normalizeIntervals(append([]gtidInterval(nil), post...))
	sub := normalizeIntervals(pre)
	for _, s := range sub {
		next := make([]gtidInterval, 0, len(cur))
		for _, iv := range cur {
			if s.end < iv.start || s.start > iv.end {
				next = append(next, iv)
				continue
			}
			if s.start > iv.start {
				next = append(next, gtidInterval{start: iv.start, end: s.start - 1})
			}
			if s.end < iv.end {
				next = append(next, gtidInterval{start: s.end + 1, end: iv.end})
			}
		}
		cur = next
	}
	return cur
}

type mariaGTIDKey struct {
	domain uint64
	server uint64
}

func computeMariaDBGTIDDiff(preRaw, postRaw string) ([]string, error) {
	preMap, err := parseMariaDBGTIDPos(preRaw)
	if err != nil {
		return nil, fmt.Errorf("parse pre-execution MariaDB GTID pos: %w", err)
	}
	postMap, err := parseMariaDBGTIDPos(postRaw)
	if err != nil {
		return nil, fmt.Errorf("parse post-execution MariaDB GTID pos: %w", err)
	}

	keys := make([]mariaGTIDKey, 0, len(postMap))
	for k := range postMap {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].domain != keys[j].domain {
			return keys[i].domain < keys[j].domain
		}
		return keys[i].server < keys[j].server
	})

	var out []string
	for _, k := range keys {
		postSeq := postMap[k]
		preSeq := preMap[k]
		if postSeq <= preSeq {
			continue
		}
		// Bound explicit sequence expansion safely (MariaDB single-change batches are bounded).
		const maxExplicitSeq = 10000
		if postSeq-preSeq > maxExplicitSeq {
			return nil, fmt.Errorf("MariaDB GTID sequence span (%d) exceeds safe flashback bound", postSeq-preSeq)
		}
		for seq := preSeq + 1; seq <= postSeq; seq++ {
			out = append(out, fmt.Sprintf("%d-%d-%d", k.domain, k.server, seq))
		}
	}
	return out, nil
}

func parseMariaDBGTIDPos(raw string) (map[mariaGTIDKey]uint64, error) {
	out := make(map[mariaGTIDKey]uint64)
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return out, nil
	}
	for _, item := range strings.Split(trimmed, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		parts := strings.Split(item, "-")
		if len(parts) != 3 {
			return nil, fmt.Errorf("malformed MariaDB GTID %q", item)
		}
		dom, err1 := strconv.ParseUint(strings.TrimSpace(parts[0]), 10, 64)
		srv, err2 := strconv.ParseUint(strings.TrimSpace(parts[1]), 10, 64)
		seq, err3 := strconv.ParseUint(strings.TrimSpace(parts[2]), 10, 64)
		if err1 != nil || err2 != nil || err3 != nil {
			return nil, fmt.Errorf("invalid MariaDB GTID %q", item)
		}
		k := mariaGTIDKey{domain: dom, server: srv}
		if seq > out[k] {
			out[k] = seq
		}
	}
	return out, nil
}
