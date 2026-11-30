package hclwf

import (
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

// tooDeep bounds how deep hclsyntax's recursive-descent parser will recurse
// BEFORE it is called: hcl has no depth limit, and a stack overflow is a fatal
// error no recover sees.
//
// It reads the tokens of hclsyntax.LexConfig, the lexer the parser itself
// consumes, and has no lexer of its own: strings, heredocs (any tag), comments
// and template escapes are whatever hclsyntax says they are, so the two cannot
// disagree about what is code.
//
// Every token that makes parser.go (hcl/v2 v2.25.0) recurse is charged to one
// depth counter; the document is refused when it passes max:
//
//   - frames, one each: OBrace (finishParsingBodyBlock/parseObjectCons,
//     parser.go:296,1415), OBrack (parseTupleCons, finishParsingForExpr and the
//     index traversal, parser.go:836,1335,1588), OParen (parenthesised term and
//     function call, parser.go:964,1166), OQuote and OHeredoc
//     (parseTemplateInner, parser.go:1051), TemplateInterp and TemplateControl
//     (ParseExpression inside a template, parser_template.go:403,476).
//   - a run of prefix operators: a Bang, or a Minus that follows no operand,
//     recurses through parseExpressionWithTraversals into
//     parseExpressionTerm again (parser.go:1073-1102). The run stays charged
//     until a token that cannot be part of the operand (a binary operator, ?, :,
//     a comma), so "!!(x)[!!(x)[" is charged for every "!".
//   - each "?" of a conditional: the true and false branches call
//     ParseExpression again (parser.go:517,537). Charged until a comma or, in a
//     frame where a newline ends the item (the body and an object), a newline.
//   - each %{if} and %{for} directive of a template, which templateParser
//     nests (parser_template.go:102-106, parseIf, parseFor), until its %{endif}
//     or %{endfor}.
//
// The count over-approximates the real recursion: it never lets a document
// through that the parser would recurse deeper on, and a closer that does not
// match the open frame closes nothing. The tokens are charged to the document
// budget. The result is the byte offset of the token that passed max.
func tooDeep(data []byte, max int) (int, bool) {
	return scanDepth(data, max, nil)
}

type frame struct {
	open    hclsyntax.TokenType
	nl      bool // a newline ends the item here
	tern    int  // "?" seen in this item
	pending int  // prefix operators of the operand in progress
	ctrl    int  // open %{if}/%{for} (template frames)
}

func (f *frame) cost() int {
	c := f.tern + f.pending + f.ctrl
	if f.open != hclsyntax.TokenNil {
		c++
	}
	return c
}

// operandEnd reports whether a token can end an operand, so that a following
// Minus is the binary operator.
func operandEnd(t hclsyntax.TokenType) bool {
	switch t {
	case hclsyntax.TokenIdent, hclsyntax.TokenNumberLit, hclsyntax.TokenCParen,
		hclsyntax.TokenCBrack, hclsyntax.TokenCBrace, hclsyntax.TokenCQuote,
		hclsyntax.TokenCHeredoc, hclsyntax.TokenTemplateSeqEnd:
		return true
	}
	return false
}

func closes(open, closer hclsyntax.TokenType) bool {
	switch closer {
	case hclsyntax.TokenCBrace:
		return open == hclsyntax.TokenOBrace
	case hclsyntax.TokenCBrack:
		return open == hclsyntax.TokenOBrack
	case hclsyntax.TokenCParen:
		return open == hclsyntax.TokenOParen
	case hclsyntax.TokenCQuote:
		return open == hclsyntax.TokenOQuote
	case hclsyntax.TokenCHeredoc:
		return open == hclsyntax.TokenOHeredoc
	case hclsyntax.TokenTemplateSeqEnd:
		return open == hclsyntax.TokenTemplateInterp || open == hclsyntax.TokenTemplateControl
	}
	return false
}

// scanDepth is tooDeep with the document budget (nil in tests that only ask
// the question): the tokens are charged before they are walked.
func scanDepth(data []byte, max int, bud *budget) (int, bool) {
	toks, _ := hclsyntax.LexConfig(data, "workflow.hcl", hcl.InitialPos)
	if bud != nil {
		bud.must(len(toks))
	}
	stack := []*frame{{nl: true}}
	total := 0
	prev := hclsyntax.TokenNil
	top := func() *frame { return stack[len(stack)-1] }
	resetPending := func() {
		f := top()
		total -= f.pending
		f.pending = 0
	}
	for i, tk := range toks {
		t := tk.Type
		if t == hclsyntax.TokenComment || t == hclsyntax.TokenEOF {
			continue
		}
		if t == hclsyntax.TokenNewline && !top().nl {
			continue // not significant here: prev is unchanged
		}
		switch t {
		case hclsyntax.TokenOBrace, hclsyntax.TokenOBrack, hclsyntax.TokenOParen,
			hclsyntax.TokenOQuote, hclsyntax.TokenOHeredoc,
			hclsyntax.TokenTemplateInterp, hclsyntax.TokenTemplateControl:
			stack = append(stack, &frame{open: t, nl: t == hclsyntax.TokenOBrace})
			total++
		case hclsyntax.TokenCBrace, hclsyntax.TokenCBrack, hclsyntax.TokenCParen,
			hclsyntax.TokenCQuote, hclsyntax.TokenCHeredoc, hclsyntax.TokenTemplateSeqEnd:
			if f := top(); closes(f.open, t) {
				total -= f.cost()
				stack = stack[:len(stack)-1]
			}
		case hclsyntax.TokenBang:
			top().pending++
			total++
		case hclsyntax.TokenMinus:
			if operandEnd(prev) {
				resetPending()
			} else {
				top().pending++
				total++
			}
		case hclsyntax.TokenQuestion:
			resetPending()
			top().tern++
			total++
		case hclsyntax.TokenColon, hclsyntax.TokenPlus, hclsyntax.TokenSlash, hclsyntax.TokenPercent,
			hclsyntax.TokenAnd, hclsyntax.TokenOr, hclsyntax.TokenEqual, hclsyntax.TokenEqualOp,
			hclsyntax.TokenNotEqual, hclsyntax.TokenLessThan, hclsyntax.TokenLessThanEq,
			hclsyntax.TokenGreaterThan, hclsyntax.TokenGreaterThanEq, hclsyntax.TokenFatArrow,
			hclsyntax.TokenEllipsis:
			resetPending()
		case hclsyntax.TokenStar:
			if prev != hclsyntax.TokenDot && prev != hclsyntax.TokenOBrack {
				resetPending() // a product; "a.*" and "a[*]" are splats, part of the operand
			}
		case hclsyntax.TokenComma, hclsyntax.TokenNewline:
			f := top()
			total -= f.pending + f.tern
			f.pending, f.tern = 0, 0
		case hclsyntax.TokenIdent:
			// the keyword of a directive: the token after %{ or %{~
			if len(stack) >= 3 && top().open == hclsyntax.TokenTemplateControl && prev == hclsyntax.TokenTemplateControl {
				if tpl := stack[len(stack)-2]; tpl.open == hclsyntax.TokenOQuote || tpl.open == hclsyntax.TokenOHeredoc {
					switch string(tk.Bytes) {
					case "if", "for":
						tpl.ctrl++
						total++
					case "endif", "endfor":
						if tpl.ctrl > 0 {
							tpl.ctrl--
							total--
						}
					}
				}
			}
		}
		prev = t
		if total > max {
			return toks[i].Range.Start.Byte, true
		}
	}
	return 0, false
}
