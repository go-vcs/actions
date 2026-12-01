package hclwf

import (
	"bytes"
	"fmt"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

// The allow-list.
//
// hashicorp/hcl/v2 has no bound of any kind: a recursive-descent parser with no
// depth limit (a stack overflow is a fatal error no recover sees) and
// superlinear passes of its own. A DENY-list ("count what recurses") was tried
// twice and was beaten twice, each time by a construct that recurses and had
// not been counted. So this is the other way round: the grammar subset a
// workflow needs is written down below, and every token or context outside it
// is refused with a named error, BEFORE hclsyntax.ParseConfig runs.
//
// It reads the tokens of hclsyntax.LexConfig, the lexer the parser itself
// consumes, and has no lexer of its own: strings, heredocs (any tag), comments
// and template escapes are whatever hclsyntax says they are.
//
// ACCEPTED, and nothing else:
//
//  1. blocks and attributes: Ident, quoted labels, "=", "{ }" bodies, newlines,
//     comments; at most maxBlocks blocks nested (the schema needs 4)
//  2. string templates: "text ${ expr } text", "$${" and "%%{" escapes (they are
//     part of the literal tokens), at most maxTemplates strings nested through
//     interpolations; a heredoc (<<TAG, <<-TAG) only as the whole value of an
//     attribute, never inside another template
//  3. literals: numbers, true/false/null (Idents), a unary "-" only directly
//     before a number literal
//  4. traversals: name.name, name[expr], f(x).name, name.* (an attribute splat)
//  5. function calls: name(expr, expr, ...) (no "..." expansion, no "::")
//  6. parentheses, lists "[ a, b ]" and objects "{ name = value }"
//  7. operators: ! (never twice in a row), == != < <= > >= && ||
//
// REFUSED: "for" expressions (a "for" right after "[" or "{"), the splat
// "[*]", template directives "%{ }", arithmetic (+ - * / %), the conditional
// "? :", ":" and "=>" and "...", "::", a run of unary operators (!! , !-, --),
// a heredoc inside another template, and every other token. The 403 workflows
// of the conformance corpus need none of them (convert/corpus_test.go).
//
// Depth. Every construct that makes the parser or the walk recurse is charged
// one unit to ONE weight, kept on a stack of frames that is never reset by a
// newline except where the parser itself ends an item at one (a block body and
// an object): each open frame "( [ { ${ \" " costs 1, each binary operator,
// "!", ".*" and each step that follows a ")" or "]" costs 1 until the item ends
// (a comma, or a newline in a body), because the tree HCL builds for a chain
// "a && b && c" or "a[b][c]" is as deep as the chain is long. The weight may not
// pass max (default 32). With no unary run, no "for", no directive and no
// conditional, nothing else recurses: the parser's loops over operators and
// steps are iterative.
//
// Superlinear passes of hclsyntax, charged before it runs:
//
//   - meldConsecutiveStringLiterals (parser_template.go:761) joins the string
//     literal tokens of a template one pair at a time, each join copying the
//     whole prefix and each removal shifting the tail: quadratic per heredoc
//     line. The scan charges the SUM OF THE PREFIX BYTES of every run of
//     literal tokens, plus the tail shifts, to maxMeld (32 MiB per document).
//   - the document is lexed twice (here and by ParseConfig): the token count is
//     charged to the budget twice.

const (
	maxBlocks    = 6        // blocks nested; workflow > job > service > credentials is 4
	maxTemplates = 4        // strings nested through interpolations
	maxMeld      = 32 << 20 // bytes copied by hclsyntax's literal melding, per document
)

// maxTokens bounds what hclsyntax allocates after the first lex: the lexer and
// the parser cost ~1.4 KiB a token measured (a text of "${a}" repeated), so
// 32768 tokens are ~45 MiB however the bytes are spread. A variable only so a
// test can lift it and see what the allow-list itself says of a bomb.
var maxTokens = 32768

type fkind int

const (
	fRoot fkind = iota
	fBlock
	fObject
	fTuple
	fIndex
	fParen
	fQuote
	fHeredoc
	fInterp
)

type frame struct {
	kind fkind
	ops  int // operators, "!", splats and chained steps of the item in progress
	// template frames: runs of literal tokens, see maxMeld
	runBytes, runToks, lits int
}

func (f *frame) isTemplate() bool { return f.kind == fQuote || f.kind == fHeredoc }

// nl reports whether a newline ends the item in this frame: only a block body
// and an object do (the parser pushes "include newlines" for them alone).
func (f *frame) nl() bool { return f.kind == fRoot || f.kind == fBlock || f.kind == fObject }

func operandEnd(t hclsyntax.TokenType) bool {
	switch t {
	case hclsyntax.TokenIdent, hclsyntax.TokenNumberLit, hclsyntax.TokenCParen,
		hclsyntax.TokenCBrack, hclsyntax.TokenCBrace, hclsyntax.TokenCQuote,
		hclsyntax.TokenCHeredoc:
		return true
	}
	return false
}

func closes(k fkind, t hclsyntax.TokenType) bool {
	switch t {
	case hclsyntax.TokenCBrace:
		return k == fBlock || k == fObject
	case hclsyntax.TokenCBrack:
		return k == fTuple || k == fIndex
	case hclsyntax.TokenCParen:
		return k == fParen
	case hclsyntax.TokenCQuote:
		return k == fQuote
	case hclsyntax.TokenCHeredoc:
		return k == fHeredoc
	case hclsyntax.TokenTemplateSeqEnd:
		return k == fInterp
	}
	return false
}

// refusal reasons for the tokens a workflow is most likely to contain by habit
var refusedTokens = map[hclsyntax.TokenType]string{
	hclsyntax.TokenPlus: "arithmetic", hclsyntax.TokenSlash: "arithmetic",
	hclsyntax.TokenPercent: "arithmetic", hclsyntax.TokenStarStar: "arithmetic",
	hclsyntax.TokenQuestion: "a conditional (?:)", hclsyntax.TokenColon: "\":\"",
	hclsyntax.TokenFatArrow: "\"=>\"", hclsyntax.TokenEllipsis: "\"...\"",
	hclsyntax.TokenDoubleColon: "\"::\"", hclsyntax.TokenTemplateControl: "a %{ } directive",
}

// scan checks data against the allow-list and returns the byte offset and the
// reason of the first refusal, or "" when the document is inside the subset.
// bud is charged before the tokens are walked (nil in tests that only ask the
// question).
func scan(data []byte, max int, bud *budget) (int, string) {
	toks, _ := hclsyntax.LexConfig(data, "workflow.hcl", hcl.InitialPos)
	if len(toks) > maxTokens {
		return len(data), fmt.Sprintf("more than %d tokens", maxTokens)
	}
	if bud != nil {
		bud.must(2 * len(toks)) // this lex, and the one of ParseConfig
	}
	stack := []*frame{{kind: fRoot}}
	top := func() *frame { return stack[len(stack)-1] }
	weight, blocks, templates := 0, 0, 0
	meld := 0
	prev := hclsyntax.TokenNil   // last significant token
	prevNN := hclsyntax.TokenNil // last significant token that is not a newline
	var bad string
	var badPos int
	refuse := func(i int, f string, a ...any) {
		if bad == "" {
			bad, badPos = fmt.Sprintf(f, a...), toks[i].Range.Start.Byte
		}
	}
	// next is the type of the next token that is neither a comment nor a newline
	next := func(i int) hclsyntax.TokenType {
		for i++; i < len(toks); i++ {
			if t := toks[i].Type; t != hclsyntax.TokenComment && t != hclsyntax.TokenNewline {
				return t
			}
		}
		return hclsyntax.TokenEOF
	}
	charge := func(n int) { top().ops += n; weight += n }
	// weight is the depth of an EXPRESSION: its frames and operators. A block
	// is not part of it (blocks have their own counter and bound), or a plain
	// condition would be refused for the depth of the workflow around it.
	push := func(k fkind) {
		stack = append(stack, &frame{kind: k})
		if k != fBlock {
			weight++
		}
	}
	pop := func() {
		f := top()
		weight -= f.ops
		if f.kind != fBlock {
			weight--
		}
		stack = stack[:len(stack)-1]
	}
	endItem := func() {
		f := top()
		weight -= f.ops
		f.ops = 0
	}
	litTok := func(f *frame, n int) {
		f.runBytes += n
		f.runToks++
		f.lits++
		if f.runToks > 1 {
			meld += f.runBytes // the join copies the whole prefix
		}
	}
	for i, tk := range toks {
		t := tk.Type
		if t == hclsyntax.TokenComment {
			// a # or // comment carries its own line break: no Newline token
			// follows it, so it ends the item the way a newline does
			if f := top(); f.nl() && bytes.HasSuffix(tk.Bytes, []byte("\n")) {
				endItem()
				prev = hclsyntax.TokenNewline
			}
			continue
		}
		if t == hclsyntax.TokenEOF {
			continue
		}
		f := top()
		if t == hclsyntax.TokenNewline && !f.nl() {
			continue // not significant here: prev is unchanged
		}
		if f.isTemplate() {
			switch t {
			case hclsyntax.TokenQuotedLit, hclsyntax.TokenStringLit:
				litTok(f, len(tk.Bytes))
			case hclsyntax.TokenTemplateInterp:
				f.runBytes, f.runToks = 0, 0
				push(fInterp)
			case hclsyntax.TokenCQuote, hclsyntax.TokenCHeredoc:
				if closes(f.kind, t) {
					meld += f.lits * (f.lits - 1) / 2 * 16 // the tail shifts of every removal
					templates--
					pop()
				} else {
					refuse(i, "unbalanced %s", t)
				}
			default:
				if why, ok := refusedTokens[t]; ok {
					refuse(i, "%s is outside the allowed subset", why)
				} else {
					refuse(i, "token %s is outside the allowed subset", t)
				}
			}
		} else {
			switch t {
			case hclsyntax.TokenNewline:
				endItem()
			case hclsyntax.TokenComma:
				endItem()
			case hclsyntax.TokenEqual, hclsyntax.TokenNumberLit:
			case hclsyntax.TokenIdent:
				if string(tk.Bytes) == "for" && (prevNN == hclsyntax.TokenOBrack || prevNN == hclsyntax.TokenOBrace) {
					refuse(i, "a for expression is outside the allowed subset")
				}
			case hclsyntax.TokenOQuote, hclsyntax.TokenOHeredoc:
				if t == hclsyntax.TokenOHeredoc && (f.kind != fBlock || prevNN != hclsyntax.TokenEqual) {
					refuse(i, "a heredoc is allowed only as the whole value of an attribute")
				}
				if templates++; templates > maxTemplates {
					refuse(i, "strings nested deeper than %d", maxTemplates)
				}
				if t == hclsyntax.TokenOQuote {
					push(fQuote)
				} else {
					push(fHeredoc)
				}
			case hclsyntax.TokenOBrace:
				if prevNN == hclsyntax.TokenIdent || prevNN == hclsyntax.TokenCQuote {
					if blocks++; blocks > maxBlocks {
						refuse(i, "blocks nested deeper than %d", maxBlocks)
					}
					push(fBlock)
				} else {
					push(fObject)
				}
			case hclsyntax.TokenOBrack:
				if operandEnd(prev) {
					charge(1) // a[b][c] nests one index per step
					push(fIndex)
				} else {
					push(fTuple)
				}
			case hclsyntax.TokenOParen:
				push(fParen)
			case hclsyntax.TokenCBrace, hclsyntax.TokenCBrack, hclsyntax.TokenCParen, hclsyntax.TokenTemplateSeqEnd:
				if len(stack) > 1 && closes(f.kind, t) {
					if f.kind == fBlock {
						blocks--
					}
					pop()
				} else {
					refuse(i, "unbalanced %s", t)
				}
			case hclsyntax.TokenDot:
				if prev == hclsyntax.TokenCParen || prev == hclsyntax.TokenCBrack || prev == hclsyntax.TokenCQuote {
					charge(1) // f(x).a and a[b].c wrap the step around the whole operand
				}
			case hclsyntax.TokenStar:
				if prev != hclsyntax.TokenDot {
					refuse(i, "arithmetic or a [*] splat is outside the allowed subset")
				}
				charge(1)
			case hclsyntax.TokenBang:
				if n := next(i); n == hclsyntax.TokenBang || n == hclsyntax.TokenMinus {
					refuse(i, "a run of unary operators is outside the allowed subset")
				}
				charge(1)
			case hclsyntax.TokenMinus:
				if operandEnd(prev) {
					refuse(i, "arithmetic is outside the allowed subset")
				} else if next(i) != hclsyntax.TokenNumberLit {
					refuse(i, "a unary minus is allowed only before a number literal")
				}
			case hclsyntax.TokenEqualOp, hclsyntax.TokenNotEqual, hclsyntax.TokenLessThan,
				hclsyntax.TokenLessThanEq, hclsyntax.TokenGreaterThan, hclsyntax.TokenGreaterThanEq,
				hclsyntax.TokenAnd, hclsyntax.TokenOr:
				charge(1)
			default:
				if why, ok := refusedTokens[t]; ok {
					refuse(i, "%s is outside the allowed subset", why)
				} else {
					refuse(i, "token %s is outside the allowed subset", t)
				}
			}
		}
		if bad == "" && weight > max {
			refuse(i, "an expression nested deeper than %d", max)
		}
		if bad == "" && meld > maxMeld {
			refuse(i, "string literals too costly for the HCL parser (more than %d MiB of joins)", maxMeld>>20)
		}
		if bad != "" {
			if bud != nil {
				bud.must(meld >> 4)
			}
			return badPos, bad
		}
		prev = t
		if t != hclsyntax.TokenNewline {
			prevNN = t
		}
	}
	if len(stack) > 1 {
		return len(data), "unterminated block, bracket or string"
	}
	if bud != nil {
		bud.must(meld >> 4) // the copies are work too
	}
	return 0, ""
}
