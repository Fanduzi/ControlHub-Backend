package dbdiag

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
)

var (
	// Matches MySQL/TiDB table-level volatile AUTO_INCREMENT=<n> and AVG_ROW_LENGTH=<n>
	// options ONLY (never column-level AUTO_INCREMENT keywords, which have no '=').
	reVolatileAutoInc   = regexp.MustCompile(`(?i)\bAUTO_INCREMENT\s*=\s*\d+\b`)
	reVolatileAvgRowLen = regexp.MustCompile(`(?i)\bAVG_ROW_LENGTH\s*=\s*\d+\b`)
	reMultiInlineSpaces = regexp.MustCompile(`[ \t]{2,}`)
	reSpaceBeforeOptEnd = regexp.MustCompile(`[ \t]+(;?)$`)
)

// NormalizeCanonicalDDL strips volatile runtime noise (such as table-level
// AUTO_INCREMENT=<n>, AVG_ROW_LENGTH=<n>, trailing semicolons, CRLF line
// endings, and trailing line whitespace) from a CREATE TABLE DDL statement,
// caps it at model.MaxCanonicalDDLBytes on a valid UTF-8 rune boundary, and
// returns the canonical DDL plus its lowercase 64-hex SHA-256 digest.
func NormalizeCanonicalDDL(engine, rawDDL string) (string, string, error) {
	cleaned := strings.ReplaceAll(rawDDL, "\r\n", "\n")
	cleaned = strings.ReplaceAll(cleaned, "\r", "\n")
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return "", "", errors.New("empty DDL statement")
	}

	eng := strings.ToLower(strings.TrimSpace(engine))
	isMySQLFamily := eng == "" || eng == model.DBDiagEngineMySQL || eng == model.DBDiagEngineTiDB
	lines := strings.Split(cleaned, "\n")
	outLines := make([]string, 0, len(lines))
	inSingleQuote := false
	for _, line := range lines {
		l := line
		if !inSingleQuote {
			l = strings.TrimRight(l, " \t")
			if isMySQLFamily && strings.HasPrefix(strings.TrimLeft(l, " \t"), ")") {
				l = normalizeMySQLTableOptionsLine(l)
			}
		}
		inSingleQuote = advanceMySQLSingleQuoteState(line, inSingleQuote)
		outLines = append(outLines, l)
	}

	// Trim leading/trailing empty lines.
	for len(outLines) > 0 && strings.TrimSpace(outLines[0]) == "" {
		outLines = outLines[1:]
	}
	for len(outLines) > 0 && strings.TrimSpace(outLines[len(outLines)-1]) == "" {
		outLines = outLines[:len(outLines)-1]
	}
	if len(outLines) == 0 {
		return "", "", errors.New("empty DDL statement after normalization")
	}

	// Strip trailing semicolon on the final line for stable canonical hashing.
	last := outLines[len(outLines)-1]
	last = strings.TrimRight(strings.TrimSuffix(strings.TrimRight(last, " \t"), ";"), " \t")
	outLines[len(outLines)-1] = last

	canonical := strings.Join(outLines, "\n")
	canonical = capCanonicalDDLBytes(canonical, model.MaxCanonicalDDLBytes)
	sum := sha256.Sum256([]byte(canonical))
	return canonical, hex.EncodeToString(sum[:]), nil
}

// advanceMySQLSingleQuoteState tracks whether a single-quoted string literal
// remains open at the end of line (handling backslash and doubled-quote escapes).
func advanceMySQLSingleQuoteState(line string, inSingleQuote bool) bool {
	n := len(line)
	for i := 0; i < n; {
		ch := line[i]
		if inSingleQuote {
			if ch == '\\' && i+1 < n {
				i += 2
				continue
			}
			if ch == '\'' {
				if i+1 < n && line[i+1] == '\'' {
					i += 2
					continue
				}
				inSingleQuote = false
			}
			i++
			continue
		}
		if ch == '\'' {
			inSingleQuote = true
			i++
			continue
		}
		if ch == '`' {
			i++
			for i < n {
				if line[i] == '`' {
					if i+1 < n && line[i+1] == '`' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		}
		if ch == '"' {
			i++
			for i < n {
				if line[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if line[i] == '"' {
					if i+1 < n && line[i+1] == '"' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		}
		i++
	}
	return inSingleQuote
}

// normalizeMySQLTableOptionsLine strips volatile MySQL/TiDB table-level options
// (AUTO_INCREMENT=<n>, AVG_ROW_LENGTH=<n>) and collapses extra inline spaces
// ONLY outside quoted literals ('...', "...", `...`), preserving quoted table
// comments and their internal whitespace verbatim.
func normalizeMySQLTableOptionsLine(line string) string {
	type segment struct {
		text   string
		quoted bool
	}
	n := len(line)
	segs := make([]segment, 0, 4)
	segStart := 0
	for i := 0; i < n; {
		ch := line[i]
		if ch == '\'' || ch == '"' || ch == '`' {
			if i > segStart {
				segs = append(segs, segment{text: line[segStart:i], quoted: false})
			}
			quoteStart := i
			quote := ch
			i++
			for i < n {
				if quote != '`' && line[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if line[i] == quote {
					if i+1 < n && line[i+1] == quote {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			segs = append(segs, segment{text: line[quoteStart:i], quoted: true})
			segStart = i
			continue
		}
		i++
	}
	if segStart < n {
		segs = append(segs, segment{text: line[segStart:], quoted: false})
	}

	var b strings.Builder
	b.Grow(len(line))
	for idx, seg := range segs {
		if seg.quoted {
			b.WriteString(seg.text)
			continue
		}
		part := reVolatileAutoInc.ReplaceAllString(seg.text, "")
		part = reVolatileAvgRowLen.ReplaceAllString(part, "")
		part = reMultiInlineSpaces.ReplaceAllString(part, " ")
		if idx == len(segs)-1 {
			part = reSpaceBeforeOptEnd.ReplaceAllString(part, "$1")
			part = strings.TrimRight(part, " \t")
		}
		b.WriteString(part)
	}
	return b.String()
}

func capCanonicalDDLBytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const marker = "\n-- [truncated]"
	limit := maxBytes - len(marker)
	if limit <= 0 {
		return s[:maxBytes]
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + marker
}

// ComputeLineUnifiedDiff computes a deterministic, context-windowed unified line
// diff between oldText and newText. Identical inputs produce an empty slice with
// added=0 and removed=0.
func ComputeLineUnifiedDiff(oldText, newText string, contextLines int) ([]model.DBTableSchemaDiffLine, int, int) {
	if contextLines < 0 {
		contextLines = 0
	}
	oldNorm := strings.ReplaceAll(strings.ReplaceAll(oldText, "\r\n", "\n"), "\r", "\n")
	newNorm := strings.ReplaceAll(strings.ReplaceAll(newText, "\r\n", "\n"), "\r", "\n")
	if oldNorm == newNorm {
		return []model.DBTableSchemaDiffLine{}, 0, 0
	}

	var oldLines, newLines []string
	if oldNorm != "" {
		oldLines = strings.Split(oldNorm, "\n")
	}
	if newNorm != "" {
		newLines = strings.Split(newNorm, "\n")
	}

	// Trim common prefix and suffix to keep LCS DP small even for wide tables.
	prefix := 0
	for prefix < len(oldLines) && prefix < len(newLines) && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	oldEnd := len(oldLines)
	newEnd := len(newLines)
	for oldEnd > prefix && newEnd > prefix && oldLines[oldEnd-1] == newLines[newEnd-1] {
		oldEnd--
		newEnd--
	}

	raw := make([]model.DBTableSchemaDiffLine, 0, len(oldLines)+len(newLines))
	for i := 0; i < prefix; i++ {
		raw = append(raw, model.DBTableSchemaDiffLine{Kind: model.DBSchemaDiffLineContext, Line: oldLines[i]})
	}

	midOld := oldLines[prefix:oldEnd]
	midNew := newLines[prefix:newEnd]

	const maxDPCells = 2_000_000
	if len(midOld)*len(midNew) <= maxDPCells {
		midDiff := lcsLineDiff(midOld, midNew)
		raw = append(raw, midDiff...)
	} else {
		for _, l := range midOld {
			raw = append(raw, model.DBTableSchemaDiffLine{Kind: model.DBSchemaDiffLineRemoved, Line: l})
		}
		for _, l := range midNew {
			raw = append(raw, model.DBTableSchemaDiffLine{Kind: model.DBSchemaDiffLineAdded, Line: l})
		}
	}

	for i := oldEnd; i < len(oldLines); i++ {
		raw = append(raw, model.DBTableSchemaDiffLine{Kind: model.DBSchemaDiffLineContext, Line: oldLines[i]})
	}

	added := 0
	removed := 0
	keep := make([]bool, len(raw))
	for i, item := range raw {
		if item.Kind == model.DBSchemaDiffLineAdded {
			added++
		} else if item.Kind == model.DBSchemaDiffLineRemoved {
			removed++
		} else {
			continue
		}
		start := i - contextLines
		if start < 0 {
			start = 0
		}
		end := i + contextLines
		if end >= len(raw) {
			end = len(raw) - 1
		}
		for k := start; k <= end; k++ {
			keep[k] = true
		}
	}

	out := make([]model.DBTableSchemaDiffLine, 0, added+removed+contextLines*4)
	for i, item := range raw {
		if keep[i] {
			out = append(out, item)
		}
	}
	return out, added, removed
}

func lcsLineDiff(a, b []string) []model.DBTableSchemaDiffLine {
	m, n := len(a), len(b)
	if m == 0 {
		out := make([]model.DBTableSchemaDiffLine, 0, n)
		for _, l := range b {
			out = append(out, model.DBTableSchemaDiffLine{Kind: model.DBSchemaDiffLineAdded, Line: l})
		}
		return out
	}
	if n == 0 {
		out := make([]model.DBTableSchemaDiffLine, 0, m)
		for _, l := range a {
			out = append(out, model.DBTableSchemaDiffLine{Kind: model.DBSchemaDiffLineRemoved, Line: l})
		}
		return out
	}

	// Suffix LCS length table: dp[i*(n+1)+j] = LCS(a[i:], b[j:]).
	cols := n + 1
	dp := make([]int, (m+1)*cols)
	for i := m - 1; i >= 0; i-- {
		row := i * cols
		nextRow := (i + 1) * cols
		for j := n - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[row+j] = dp[nextRow+j+1] + 1
			} else if dp[nextRow+j] >= dp[row+j+1] {
				dp[row+j] = dp[nextRow+j]
			} else {
				dp[row+j] = dp[row+j+1]
			}
		}
	}

	out := make([]model.DBTableSchemaDiffLine, 0, m+n)
	i, j := 0, 0
	for i < m && j < n {
		if a[i] == b[j] {
			out = append(out, model.DBTableSchemaDiffLine{Kind: model.DBSchemaDiffLineContext, Line: a[i]})
			i++
			j++
		} else if dp[(i+1)*cols+j] >= dp[i*cols+j+1] {
			out = append(out, model.DBTableSchemaDiffLine{Kind: model.DBSchemaDiffLineRemoved, Line: a[i]})
			i++
		} else {
			out = append(out, model.DBTableSchemaDiffLine{Kind: model.DBSchemaDiffLineAdded, Line: b[j]})
			j++
		}
	}
	for i < m {
		out = append(out, model.DBTableSchemaDiffLine{Kind: model.DBSchemaDiffLineRemoved, Line: a[i]})
		i++
	}
	for j < n {
		out = append(out, model.DBTableSchemaDiffLine{Kind: model.DBSchemaDiffLineAdded, Line: b[j]})
		j++
	}
	return out
}
