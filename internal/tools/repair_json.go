package tools

import (
	"encoding/json"
	"strings"
)

// repairJSONBody applies only lexically safe repairs to a candidate JSON
// document: single-quote normalization, escaping of raw control characters
// inside string literals, and removal of trailing commas. It never rewrites
// content inside quoted strings, so code payloads survive byte for byte.
func repairJSONBody(body string) (string, bool) {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return trimmed, false
	}
	if json.Valid([]byte(trimmed)) {
		return trimmed, false
	}

	requoted, requotedChanged := normalizeSingleQuotes(trimmed)
	escaped, escapedChanged := escapeControlCharsAndTrailingCommas(requoted)
	escaped = strings.TrimSpace(escaped)
	changed := requotedChanged || escapedChanged
	if changed && json.Valid([]byte(escaped)) {
		return escaped, true
	}
	return escaped, false
}

// normalizeSingleQuotes converts single-quoted JSON strings into double-quoted
// ones. It is only attempted when the input is not already valid JSON and only
// outside existing double-quoted strings, so an apostrophe inside prose is
// never treated as a delimiter by accident.
func normalizeSingleQuotes(s string) (string, bool) {
	if !strings.ContainsRune(s, '\'') {
		return s, false
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	inDouble := false
	inSingle := false
	escaped := false
	converted := false

	for i := 0; i < len(s); i++ {
		c := s[i]
		if inDouble {
			b.WriteByte(c)
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inDouble = false
			}
			continue
		}
		if inSingle {
			switch {
			case escaped:
				b.WriteByte(c)
				escaped = false
			case c == '\\':
				if i+1 < len(s) && s[i+1] == '\'' {
					b.WriteByte('\'')
					i++
				} else {
					b.WriteByte('\\')
					escaped = true
				}
			case c == '\'':
				b.WriteByte('"')
				inSingle = false
			case c == '"':
				b.WriteString(`\"`)
			default:
				b.WriteByte(c)
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
			b.WriteByte(c)
		case '\'':
			inSingle = true
			converted = true
			b.WriteByte('"')
		default:
			b.WriteByte(c)
		}
	}
	if !converted {
		return s, false
	}
	return b.String(), true
}

const hexDigits = "0123456789abcdef"

func writeControlEscape(b *strings.Builder, c byte) {
	switch c {
	case '\n':
		b.WriteString(`\n`)
	case '\r':
		b.WriteString(`\r`)
	case '\t':
		b.WriteString(`\t`)
	case '\b':
		b.WriteString(`\b`)
	case '\f':
		b.WriteString(`\f`)
	default:
		b.WriteString(`\u00`)
		b.WriteByte(hexDigits[c>>4])
		b.WriteByte(hexDigits[c&0x0f])
	}
}

// escapeControlCharsAndTrailingCommas walks the document with a string-state
// machine. Inside a string it escapes raw newlines, tabs, and other control
// bytes; outside a string it drops a comma whose next significant byte closes
// an object or array.
func escapeControlCharsAndTrailingCommas(s string) (string, bool) {
	var b strings.Builder
	b.Grow(len(s) + 16)
	inString := false
	escaped := false
	changed := false

	for i := 0; i < len(s); i++ {
		c := s[i]
		if inString {
			if escaped {
				b.WriteByte(c)
				escaped = false
				continue
			}
			switch {
			case c == '\\':
				b.WriteByte(c)
				escaped = true
			case c == '"':
				b.WriteByte(c)
				inString = false
			case c < 0x20:
				writeControlEscape(&b, c)
				changed = true
			default:
				b.WriteByte(c)
			}
			continue
		}
		switch c {
		case '"':
			b.WriteByte(c)
			inString = true
		case ',':
			j := i + 1
			for j < len(s) && isJSONSpace(s[j]) {
				j++
			}
			if j < len(s) && (s[j] == '}' || s[j] == ']') {
				changed = true
				continue
			}
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String(), changed
}

func isJSONSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}
