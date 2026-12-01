package convert

import (
	"fmt"
	"strings"
)

// quoteBody escapes s for the inside of an HCL quoted string or template: the
// backslash and the quote, the control characters, and the two openers of an
// interpolation and a directive, which a literal "${" and "%{" must not form.
func quoteBody(s string) string {
	var sb strings.Builder
	sb.Grow(len(s) + 2)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\':
			sb.WriteString(`\\`)
		case c == '"':
			sb.WriteString(`\"`)
		case c == '\n':
			sb.WriteString(`\n`)
		case c == '\r':
			sb.WriteString(`\r`)
		case c == '\t':
			sb.WriteString(`\t`)
		case c < 0x20 || c == 0x7f:
			fmt.Fprintf(&sb, `\u%04X`, c)
		case (c == '$' || c == '%') && i+1 < len(s) && s[i+1] == '{':
			// $${ and %%{ are HCL's spellings of a literal ${ and %{
			sb.WriteByte(c)
			sb.WriteByte(c)
		default:
			sb.WriteByte(c)
		}
	}
	return sb.String()
}

// quote writes s as an HCL quoted string.
func quote(s string) string { return `"` + quoteBody(s) + `"` }

// escapeText escapes s for a heredoc body, where only the openers matter.
func escapeText(s string) string {
	s = strings.ReplaceAll(s, "${", "$${")
	return strings.ReplaceAll(s, "%{", "%%{")
}

// ident reports whether s can be written as a bare object key: a name of
// ASCII letters, digits, "_" and "-", not starting with a digit or a dash, and
// not a word HCL reads as a value.
func ident(s string) bool {
	if s == "" || s == "true" || s == "false" || s == "null" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_':
		case i > 0 && (c >= '0' && c <= '9' || c == '-'):
		default:
			return false
		}
	}
	return true
}

// hclNumber reports whether s is spelled the way an HCL number is: digits, an
// optional fraction, an optional exponent, an optional leading minus.
func hclNumber(s string) bool {
	i := 0
	if i < len(s) && s[i] == '-' {
		i++
	}
	digits := func() bool {
		start := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		return i > start
	}
	if !digits() {
		return false
	}
	if i < len(s) && s[i] == '.' {
		i++
		if !digits() {
			return false
		}
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		if !digits() {
			return false
		}
	}
	return i == len(s)
}
