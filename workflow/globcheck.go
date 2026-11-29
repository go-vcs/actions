package workflow

import (
	"fmt"
	"strings"
)

// maxGlobPattern is the longest filter pattern; the planner's own bound
// (plan.MaxPattern) is the same number and a test holds them equal.
const maxGlobPattern = 1024

// checkGlob reports what the planner would refuse in a filter pattern when it
// compiled it: a pattern too long, an unclosed or empty '[' class, a reversed
// range. The rules are those of the planner's compileGlob, which a test in the
// plan package holds in agreement with this function.
func checkGlob(p string) error {
	if len(p) > maxGlobPattern {
		return fmt.Errorf("glob pattern longer than %d bytes", maxGlobPattern)
	}
	for i := 0; i < len(p); i++ {
		switch c := p[i]; {
		case c == '[':
			end := strings.IndexByte(p[i+1:], ']')
			if end <= 0 {
				return fmt.Errorf("glob pattern has an unclosed '['")
			}
			body := p[i+1 : i+1+end]
			if body[0] == '!' {
				body = body[1:]
			}
			if body == "" {
				return fmt.Errorf("glob pattern has an empty class")
			}
			for k := 0; k < len(body); k++ {
				lo, hi := body[k], body[k]
				if k+2 < len(body) && body[k+1] == '-' {
					hi = body[k+2]
					k += 2
				}
				if lo > hi {
					return fmt.Errorf("glob pattern has a reversed range")
				}
			}
			i += 1 + end
		case c == '\\' && i+1 < len(p):
			i++
		}
	}
	return nil
}

// CheckFilter validates a filter list as the planner reads it, so that a
// workflow whose filter can never be matched is refused when it is parsed and
// not when an event arrives. positive is true for branches, tags and paths:
// a list of only negated patterns can never match there.
func CheckFilter(patterns []string, positive bool) error {
	seen := false // a pattern that is not negated
	for _, p := range patterns {
		if positive {
			if !strings.HasPrefix(p, "!") {
				seen = true
			}
			p = strings.TrimPrefix(p, "!")
		}
		if err := checkGlob(p); err != nil {
			return err
		}
	}
	if positive && len(patterns) > 0 && !seen {
		return fmt.Errorf("a filter of only negated patterns can never match")
	}
	return nil
}
