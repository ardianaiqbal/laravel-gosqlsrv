package telemetry

import (
	"log/slog"
	"strings"
)

// SQL is a query's text for a framework log line, which logs it as written
// and exports it as a span event sanitized as a span's db.query.text is.
type SQL struct {
	Text string
	// DoubleQuotedStrings is set for MySQL, which reads "..." as a string
	// rather than an identifier.
	DoubleQuotedStrings bool
}

// LogValue returns the query as written, for the application's logs.
func (q SQL) LogValue() slog.Value { return slog.StringValue(q.Text) }

// SanitizeSQL returns query with each literal replaced by ?: quoted
// strings, including PostgreSQL's E'…' and dollar-quoted strings, numbers,
// and hex and binary literals. Placeholders, identifiers, keywords, and
// comments stay as written. doubleQuoted reads "…" as a string, as MySQL
// does, rather than an identifier. It reports false when it can't read
// query, such as for an unterminated string, so the span leaves it out.
func SanitizeSQL(query string, doubleQuoted bool) (string, bool) {
	var out strings.Builder
	out.Grow(len(query))
	for i := 0; i < len(query); {
		c := query[i]
		switch {
		case c == '-' && strings.HasPrefix(query[i:], "--"):
			end := strings.IndexByte(query[i:], '\n')
			if end < 0 {
				end = len(query) - i
			}
			out.WriteString(query[i : i+end])
			i += end
		case c == '/' && strings.HasPrefix(query[i:], "/*"):
			end := strings.Index(query[i+2:], "*/")
			if end < 0 {
				return "", false
			}
			out.WriteString(query[i : i+2+end+2])
			i += 2 + end + 2
		case c == '\'' || c == '"' && doubleQuoted:
			end, ok := quoted(query, i, c)
			if !ok {
				return "", false
			}
			out.WriteByte('?')
			i = end
		case c == '"' || c == '`':
			end := strings.IndexByte(query[i+1:], c)
			if end < 0 {
				return "", false
			}
			out.WriteString(query[i : i+1+end+1])
			i += 1 + end + 1
		case c == '[':
			end, ok := bracketed(query, i)
			if !ok {
				return "", false
			}
			out.WriteString(query[i:end])
			i = end
		case c == '$' && i+1 < len(query) && !isDigit(query[i+1]) && !identifierBefore(query, i):
			end, ok := dollarQuoted(query, i)
			if !ok {
				out.WriteByte(c)
				i++
				continue
			}
			out.WriteByte('?')
			i = end
		case isPrefixedString(query, i):
			end, ok := quoted(query, i+1, '\'')
			if !ok {
				return "", false
			}
			out.WriteByte('?')
			i = end
		case (isDigit(c) || c == '.' && i+1 < len(query) && isDigit(query[i+1])) && !identifierBefore(query, i):
			out.WriteByte('?')
			i = numberEnd(query, i)
		case isIdentifier(c):
			start := i
			for i < len(query) && isIdentifier(query[i]) {
				i++
			}
			out.WriteString(query[start:i])
		default:
			out.WriteByte(c)
			i++
		}
	}

	return out.String(), true
}

// bracketed returns the end of a SQL Server [identifier], where ]] escapes ].
func bracketed(query string, start int) (int, bool) {
	for i := start + 1; i < len(query); i++ {
		if query[i] == ']' {
			if i+1 < len(query) && query[i+1] == ']' {
				i++
				continue
			}
			return i + 1, true
		}
	}

	return 0, false
}

// quoted returns the end of the string that starts with quote at start. A
// doubled quote or a backslash escapes the next character.
func quoted(query string, start int, quote byte) (int, bool) {
	for i := start + 1; i < len(query); i++ {
		switch query[i] {
		case '\\':
			i++
		case quote:
			if i+1 < len(query) && query[i+1] == quote {
				i++
				continue
			}
			return i + 1, true
		}
	}

	return 0, false
}

// dollarQuoted returns the end of PostgreSQL's $tag$…$tag$ string that
// starts at start, or false when start isn't one.
func dollarQuoted(query string, start int) (int, bool) {
	close := strings.IndexByte(query[start+1:], '$')
	if close < 0 {
		return 0, false
	}
	tag := query[start : start+1+close+1]
	for _, c := range []byte(tag[1 : len(tag)-1]) {
		if !isIdentifier(c) {
			return 0, false
		}
	}
	end := strings.Index(query[start+len(tag):], tag)
	if end < 0 {
		return 0, false
	}

	return start + len(tag) + end + len(tag), true
}

// isPrefixedString reports whether a string with a one-letter prefix, such
// as E'…', X'…', B'…', or N'…', starts at i.
func isPrefixedString(query string, i int) bool {
	if i+1 >= len(query) || query[i+1] != '\'' || identifierBefore(query, i) {
		return false
	}
	switch query[i] {
	case 'e', 'E', 'x', 'X', 'b', 'B', 'n', 'N':
		return true
	}

	return false
}

// numberEnd returns the end of the number that starts at start, such as
// 42, 1.5e-3, 0x1F, or 0b101.
func numberEnd(query string, start int) int {
	i := start
	if strings.HasPrefix(query[i:], "0x") || strings.HasPrefix(query[i:], "0X") || strings.HasPrefix(query[i:], "0b") || strings.HasPrefix(query[i:], "0B") {
		i += 2
		for i < len(query) && isIdentifier(query[i]) {
			i++
		}
		return i
	}
	for i < len(query) && (isDigit(query[i]) || query[i] == '.') {
		i++
	}
	if i < len(query) && (query[i] == 'e' || query[i] == 'E') {
		i++
		if i < len(query) && (query[i] == '+' || query[i] == '-') {
			i++
		}
		for i < len(query) && isDigit(query[i]) {
			i++
		}
	}

	return i
}

// identifierBefore reports whether the character before i continues an
// identifier or a placeholder, as the 1 in t1 or $1 does.
func identifierBefore(query string, i int) bool {
	return i > 0 && (isIdentifier(query[i-1]) || query[i-1] == '$' || query[i-1] == ':' || query[i-1] == '@')
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isIdentifier(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || isDigit(c) || c >= 0x80
}
