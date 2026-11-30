package hclwf

// tooDeep is the pre-scan that runs BEFORE hcl.ParseConfig, which has no depth
// bound of its own. It follows quoted strings, interpolations, heredocs and
// comments, so a bracket inside a string neither counts nor hides a real one: a
// count that ignored strings could be driven negative by a string of closers
// and then undercount (TestScanSound drives exactly that).
//
// A frame is an open bracket, an open interpolation, an open string or an open
// heredoc; frames inside strings count, so "${ ${ ${" is as deep as it looks.
// It returns the byte offset where the stack first exceeds max.
func tooDeep(data []byte, max int) (int, bool) {
	const (
		fBracket = iota // ( [ {
		fInterp         // ${ or %{ inside a string or heredoc
		fString         // an open quoted string
		fHeredoc        // an open heredoc body
	)
	var st []byte
	var tags [][]byte // terminators of the open heredocs
	push := func(f byte) bool {
		st = append(st, f)
		return len(st) > max
	}
	// interp reports a ${ or %{. The $${ and %%{ escapes count too: reading
	// them as interpolations can only overcount, never undercount.
	interp := func(i int) bool {
		c := data[i]
		return (c == '$' || c == '%') && i+1 < len(data) && data[i+1] == '{'
	}
	for i := 0; i < len(data); {
		top := byte(255)
		if len(st) > 0 {
			top = st[len(st)-1]
		}
		c := data[i]
		switch top {
		case fString:
			switch {
			case c == '\\':
				i += 2
				continue
			case c == '"' || c == '\n':
				st = st[:len(st)-1]
			case interp(i):
				if push(fInterp) {
					return i, true
				}
				i += 2
				continue
			}
		case fHeredoc:
			switch {
			case c == '\n':
				j := i + 1
				for j < len(data) && (data[j] == ' ' || data[j] == '\t') {
					j++
				}
				t := tags[len(tags)-1]
				if j+len(t) <= len(data) && string(data[j:j+len(t)]) == string(t) {
					k := j + len(t)
					if k == len(data) || data[k] == '\n' || data[k] == '\r' {
						st = st[:len(st)-1]
						tags = tags[:len(tags)-1]
						i = k
						continue
					}
				}
			case interp(i):
				if push(fInterp) {
					return i, true
				}
				i += 2
				continue
			}
		default: // code, inside a bracket or an interpolation
			switch c {
			case '"':
				if push(fString) {
					return i, true
				}
			case '(', '[', '{':
				if push(fBracket) {
					return i, true
				}
			case ')', ']', '}':
				if len(st) > 0 {
					st = st[:len(st)-1]
				}
			case '#':
				i = skipLine(data, i)
				continue
			case '/':
				if i+1 < len(data) && data[i+1] == '/' {
					i = skipLine(data, i)
					continue
				}
				if i+1 < len(data) && data[i+1] == '*' {
					i = skipBlockComment(data, i+2)
					continue
				}
			case '<':
				if t, n := heredocTag(data, i); n > 0 {
					if push(fHeredoc) {
						return i, true
					}
					tags = append(tags, t)
					i += n
					continue
				}
			}
		}
		i++
	}
	return 0, false
}

func skipLine(data []byte, i int) int {
	for i < len(data) && data[i] != '\n' {
		i++
	}
	return i
}

func skipBlockComment(data []byte, i int) int {
	for i+1 < len(data) {
		if data[i] == '*' && data[i+1] == '/' {
			return i + 2
		}
		i++
	}
	return len(data)
}

// heredocTag recognises <<TAG or <<-TAG followed by a newline at data[i:], and
// returns the tag and the number of bytes up to and including the newline.
func heredocTag(data []byte, i int) ([]byte, int) {
	j := i
	if !(j+1 < len(data) && data[j] == '<' && data[j+1] == '<') {
		return nil, 0
	}
	j += 2
	if j < len(data) && data[j] == '-' {
		j++
	}
	s := j
	for j < len(data) && (data[j] == '_' || data[j] >= 'a' && data[j] <= 'z' || data[j] >= 'A' && data[j] <= 'Z' || data[j] >= '0' && data[j] <= '9') {
		j++
	}
	if j == s {
		return nil, 0
	}
	tag := data[s:j]
	if j < len(data) && data[j] == '\r' {
		j++
	}
	if j < len(data) && data[j] == '\n' {
		return tag, j + 1 - i
	}
	return nil, 0
}
