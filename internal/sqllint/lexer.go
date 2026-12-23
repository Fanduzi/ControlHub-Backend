package sqllint

import (
	"errors"
	"strings"
	"unicode"
)

type lexedStatement struct {
	effectiveSQL         string
	hasExecutableComment bool
}

func isMySQLSpaceOrControl(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f' || b == '\v'
}

func isIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b >= 0x80
}

func isIdentPart(b byte) bool {
	return isIdentStart(b) || (b >= '0' && b <= '9')
}

// matchDollarTag checks if s[pos:] begins with a valid PostgreSQL dollar-quote
// delimiter ($tag$ or $$) and returns the full delimiter string (including both '$').
func matchDollarTag(s string, pos int) (string, bool) {
	if pos >= len(s) || s[pos] != '$' {
		return "", false
	}
	j := pos + 1
	if j < len(s) && s[j] == '$' {
		return "$$", true
	}
	if j >= len(s) || !isIdentStart(s[j]) {
		return "", false
	}
	j++
	for j < len(s) && isIdentPart(s[j]) {
		j++
	}
	if j < len(s) && s[j] == '$' {
		return s[pos : j+1], true
	}
	return "", false
}

func containsExecutableComment(sqlText string) bool {
	return strings.Contains(sqlText, "/*!")
}

// skipMySQLExecVersionDigits advances past a valid MySQL version prefix inside
// /*! ... */ matching MySQL/Vitess rules: skip 5 digits (e.g. /*!50000 ...*/),
// or 6 digits strictly for MySQL 8.0.34+ 08xxxx/09xxxx format. If fewer than 5
// consecutive digits follow /*! (e.g. /*!1*/ or /*!1=1*/), returns pos unchanged
// so the digits remain in the effective SQL stream.
func skipMySQLExecVersionDigits(s string, pos int) int {
	n := len(s)
	end := pos
	for end < n && s[end] >= '0' && s[end] <= '9' && end-pos < 6 {
		end++
	}
	count := end - pos
	if count < 5 {
		return pos
	}
	if count == 6 && s[pos] == '0' && s[pos+1] >= '8' {
		return pos + 6
	}
	return pos + 5
}

// splitStatements splits a SQL script into individual statements while respecting
// single/double/backtick/dollar quotes and SQL comments. In MySQL mode,
// executable comments (/*!...*/) are NEVER stripped silently: their body is
// unpacked into the effective SQL stream and flagged on every statement they touch.
// When a lexical error occurs (e.g. an unclosed quote/comment in a trailing
// statement), all completed prefix statements are still returned alongside the
// raw malformed tail so callers run full AST analysis on every completed prefix.
func splitStatements(sqlText, engine string) ([]lexedStatement, string, error) {
	n := len(sqlText)
	var (
		out         []lexedStatement
		buf         strings.Builder
		hasCode     bool
		hasExec     bool
		inExecBlock bool
		prevByte    byte
		stmtStart   int
	)

	flush := func() {
		if hasCode || hasExec {
			trimmed := strings.TrimSpace(buf.String())
			if trimmed != "" || hasExec {
				out = append(out, lexedStatement{
					effectiveSQL:         trimmed,
					hasExecutableComment: hasExec,
				})
			}
		}
		buf.Reset()
		hasCode = false
		hasExec = inExecBlock
	}

	for i := 0; i < n; {
		ch := sqlText[i]

		// Closing marker of an active MySQL executable comment.
		if inExecBlock && ch == '*' && i+1 < n && sqlText[i+1] == '/' {
			inExecBlock = false
			buf.WriteByte(' ')
			i += 2
			prevByte = ' '
			continue
		}

		// Line comments: -- ...
		if ch == '-' && i+1 < n && sqlText[i+1] == '-' {
			isLineComment := engine == EnginePostgreSQL || i+2 >= n || isMySQLSpaceOrControl(sqlText[i+2])
			if isLineComment {
				i += 2
				for i < n && sqlText[i] != '\n' {
					i++
				}
				buf.WriteByte('\n')
				prevByte = '\n'
				continue
			}
		}

		// MySQL # line comment.
		if isMySQLDialect(engine) && ch == '#' {
			i++
			for i < n && sqlText[i] != '\n' {
				i++
			}
			buf.WriteByte('\n')
			prevByte = '\n'
			continue
		}

		// Block comments: /* ... */ (and MySQL /*! ... */ executable comments).
		if ch == '/' && i+1 < n && sqlText[i+1] == '*' {
			if isMySQLDialect(engine) && i+2 < n && sqlText[i+2] == '!' {
				// MySQL executable comment: unpack body and flag it.
				hasExec = true
				inExecBlock = true
				i = skipMySQLExecVersionDigits(sqlText, i+3)
				buf.WriteByte(' ')
				prevByte = ' '
				continue
			}
			// Ordinary block comment (nested in PostgreSQL).
			depth := 1
			i += 2
			for i < n && depth > 0 {
				if engine == EnginePostgreSQL && sqlText[i] == '/' && i+1 < n && sqlText[i+1] == '*' {
					depth++
					i += 2
					continue
				}
				if sqlText[i] == '*' && i+1 < n && sqlText[i+1] == '/' {
					depth--
					i += 2
					continue
				}
				i++
			}
			if depth > 0 {
				return out, sqlText[stmtStart:], errors.New("unterminated block comment")
			}
			buf.WriteByte(' ')
			prevByte = ' '
			continue
		}

		// Single-quoted string literal ('...' or PG E'...').
		if ch == '\'' {
			backslashEscapes := isMySQLDialect(engine)
			if engine == EnginePostgreSQL && (prevByte == 'E' || prevByte == 'e') {
				// Check whether the E/e prefix stood alone (not part of an identifier).
				s := buf.String()
				if len(s) == 1 || (len(s) >= 2 && !isIdentPart(s[len(s)-2])) {
					backslashEscapes = true
				}
			}
			buf.WriteByte(ch)
			hasCode = true
			i++
			closed := false
			for i < n {
				c := sqlText[i]
				buf.WriteByte(c)
				if backslashEscapes && c == '\\' && i+1 < n {
					i++
					buf.WriteByte(sqlText[i])
					i++
					continue
				}
				if c == '\'' {
					if i+1 < n && sqlText[i+1] == '\'' {
						i++
						buf.WriteByte(sqlText[i])
						i++
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return out, sqlText[stmtStart:], errors.New("unterminated single-quoted string literal")
			}
			prevByte = '\''
			continue
		}

		// Double-quoted identifier / string literal.
		if ch == '"' {
			buf.WriteByte(ch)
			hasCode = true
			i++
			closed := false
			for i < n {
				c := sqlText[i]
				buf.WriteByte(c)
				if isMySQLDialect(engine) && c == '\\' && i+1 < n {
					i++
					buf.WriteByte(sqlText[i])
					i++
					continue
				}
				if c == '"' {
					if i+1 < n && sqlText[i+1] == '"' {
						i++
						buf.WriteByte(sqlText[i])
						i++
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return out, sqlText[stmtStart:], errors.New("unterminated double-quoted identifier or string")
			}
			prevByte = '"'
			continue
		}

		// MySQL backtick identifier.
		if isMySQLDialect(engine) && ch == '`' {
			buf.WriteByte(ch)
			hasCode = true
			i++
			closed := false
			for i < n {
				c := sqlText[i]
				buf.WriteByte(c)
				if c == '`' {
					if i+1 < n && sqlText[i+1] == '`' {
						i++
						buf.WriteByte(sqlText[i])
						i++
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return out, sqlText[stmtStart:], errors.New("unterminated backtick identifier")
			}
			prevByte = '`'
			continue
		}

		// PostgreSQL dollar-quoted string ($tag$...$tag$).
		if engine == EnginePostgreSQL && ch == '$' {
			if tag, ok := matchDollarTag(sqlText, i); ok {
				buf.WriteString(tag)
				hasCode = true
				i += len(tag)
				endIdx := strings.Index(sqlText[i:], tag)
				if endIdx < 0 {
					return out, sqlText[stmtStart:], errors.New("unterminated dollar-quoted string literal")
				}
				buf.WriteString(sqlText[i : i+endIdx+len(tag)])
				i += endIdx + len(tag)
				prevByte = '$'
				continue
			}
		}

		// Statement separator.
		if ch == ';' {
			flush()
			i++
			stmtStart = i
			prevByte = ';'
			continue
		}

		buf.WriteByte(ch)
		if !unicode.IsSpace(rune(ch)) {
			hasCode = true
		}
		prevByte = ch
		i++
	}

	if inExecBlock {
		return out, sqlText[stmtStart:], errors.New("unterminated MySQL executable comment")
	}
	flush()
	return out, "", nil
}

type tokenKind int

const (
	tokWord tokenKind = iota
	tokString
	tokSymbol
)

type sqlToken struct {
	kind  tokenKind
	upper string
	raw   string
}

// tokenizeSQL strips comments and produces a bounded token stream for the
// fail-closed fallback scanner so keywords inside comments or string literals
// never trigger false positives.
func tokenizeSQL(sqlText, engine string) []sqlToken {
	n := len(sqlText)
	var toks []sqlToken
	for i := 0; i < n; {
		ch := sqlText[i]
		if isMySQLSpaceOrControl(ch) {
			i++
			continue
		}
		// Comments
		if ch == '-' && i+1 < n && sqlText[i+1] == '-' {
			if engine == EnginePostgreSQL || i+2 >= n || isMySQLSpaceOrControl(sqlText[i+2]) {
				i += 2
				for i < n && sqlText[i] != '\n' {
					i++
				}
				continue
			}
		}
		if isMySQLDialect(engine) && ch == '#' {
			i++
			for i < n && sqlText[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '/' && i+1 < n && sqlText[i+1] == '*' {
			if isMySQLDialect(engine) && i+2 < n && sqlText[i+2] == '!' {
				i = skipMySQLExecVersionDigits(sqlText, i+3)
				continue
			}
			depth := 1
			i += 2
			for i < n && depth > 0 {
				if engine == EnginePostgreSQL && sqlText[i] == '/' && i+1 < n && sqlText[i+1] == '*' {
					depth++
					i += 2
					continue
				}
				if sqlText[i] == '*' && i+1 < n && sqlText[i+1] == '/' {
					depth--
					i += 2
					continue
				}
				i++
			}
			continue
		}
		if ch == '*' && i+1 < n && sqlText[i+1] == '/' {
			i += 2
			continue
		}
		// Single-quoted string (with MySQL backslash escapes and PG E'...' escape strings)
		if ch == '\'' {
			backslashEscapes := isMySQLDialect(engine)
			if engine == EnginePostgreSQL && i > 0 && (sqlText[i-1] == 'E' || sqlText[i-1] == 'e') {
				if i == 1 || !isIdentPart(sqlText[i-2]) {
					backslashEscapes = true
				}
			}
			start := i
			i++
			for i < n {
				if backslashEscapes && sqlText[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if sqlText[i] == '\'' {
					if i+1 < n && sqlText[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			raw := sqlText[start:i]
			toks = append(toks, sqlToken{kind: tokString, raw: raw, upper: strings.ToUpper(raw)})
			continue
		}
		// Dollar-quoted string (PG)
		if engine == EnginePostgreSQL && ch == '$' {
			if tag, ok := matchDollarTag(sqlText, i); ok {
				start := i
				i += len(tag)
				if endIdx := strings.Index(sqlText[i:], tag); endIdx >= 0 {
					i += endIdx + len(tag)
				} else {
					i = n
				}
				raw := sqlText[start:i]
				toks = append(toks, sqlToken{kind: tokString, raw: raw, upper: strings.ToUpper(raw)})
				continue
			}
		}
		// Backtick or double-quoted identifier / MySQL double-quoted string
		if ch == '"' || (isMySQLDialect(engine) && ch == '`') {
			quote := ch
			i++
			start := i
			for i < n {
				if isMySQLDialect(engine) && quote == '"' && sqlText[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if sqlText[i] == quote {
					if i+1 < n && sqlText[i+1] == quote {
						i += 2
						continue
					}
					break
				}
				i++
			}
			val := sqlText[start:i]
			if i < n {
				i++
			}
			toks = append(toks, sqlToken{kind: tokWord, raw: val, upper: strings.ToUpper(val)})
			continue
		}
		// Words / keywords / @@system_var
		if isIdentStart(ch) || (ch >= '0' && ch <= '9') || ch == '@' {
			start := i
			i++
			for i < n && (isIdentPart(sqlText[i]) || sqlText[i] == '@' || sqlText[i] == '$') {
				i++
			}
			raw := sqlText[start:i]
			toks = append(toks, sqlToken{kind: tokWord, raw: raw, upper: strings.ToUpper(raw)})
			continue
		}
		toks = append(toks, sqlToken{kind: tokSymbol, raw: string(ch), upper: string(ch)})
		i++
	}
	return toks
}
