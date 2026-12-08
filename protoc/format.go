package protoc

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/easyp-tech/easyprotoc/lexer"
	"github.com/easyp-tech/easyprotoc/parser"
)

// FormatOptions configures indentation for Format.
type FormatOptions struct {
	IndentSize int  // Number of spaces per indentation level when UseTabs is false (default 2).
	UseTabs    bool // Emit tabs instead of spaces for indentation.
}

type fmtTok struct {
	kind      lexer.Kind
	text      string
	startLine int
	endLine   int
}

// Format formats valid Protocol Buffers source code while preserving all
// comments and tokens. It returns an error when src contains syntax errors.
func Format(src []byte, opts FormatOptions) ([]byte, error) {
	if len(src) == 0 {
		return nil, nil
	}

	ts := lexer.NewTokenStream(len(src)/12+8, len(src)/48+8)
	if err := lexer.Lex(src, ts); err != nil {
		return nil, fmt.Errorf("lex: %w", err)
	}
	for i := 0; i < ts.Len(); i++ {
		if ts.Kinds[i] == lexer.KindError {
			return nil, errors.New("cannot format file with lexical errors")
		}
	}
	p := parser.NewParser(src, ts, "input.proto")
	ast, err := p.ParseFile()
	if err != nil && (ast == nil || len(ast.Errors) == 0) {
		return nil, fmt.Errorf("parse: %w", err)
	}
	if hasSyntaxErrors(ast) {
		return nil, errors.New("cannot format file with syntax errors")
	}

	n := ts.Len()
	if n == 0 {
		return []byte{}, nil
	}

	indentUnit := "  "
	if opts.UseTabs {
		indentUnit = "\t"
	} else if opts.IndentSize > 0 {
		indentUnit = strings.Repeat(" ", opts.IndentSize)
	}

	toks := make([]fmtTok, n)
	for i := 0; i < n; i++ {
		s := ts.Starts[i]
		e := s + ts.Lens[i]
		sLine, _ := ts.LineCol(src, s)
		eLine, _ := ts.LineCol(src, e)
		raw := string(src[s:e])
		if ts.Kinds[i] == lexer.KindLineComment {
			raw = strings.TrimRight(raw, " \t\r")
		}
		toks[i] = fmtTok{
			kind:      ts.Kinds[i],
			text:      raw,
			startLine: sLine,
			endLine:   eLine,
		}
	}

	// Precompute matching brace indices and whether a brace pair is empty or single-line inline.
	matchBrace := make(map[int]int)
	braceInline := make(map[int]bool)
	braceEmpty := make(map[int]bool)
	var braceStack []int
	for i, tk := range toks {
		if tk.kind == lexer.KindPunct && tk.text == "{" {
			braceStack = append(braceStack, i)
		} else if tk.kind == lexer.KindPunct && tk.text == "}" && len(braceStack) > 0 {
			openIdx := braceStack[len(braceStack)-1]
			braceStack = braceStack[:len(braceStack)-1]
			matchBrace[openIdx] = i
			matchBrace[i] = openIdx
			if i == openIdx+1 {
				braceEmpty[openIdx] = true
				braceInline[openIdx] = true
				braceInline[i] = true
			} else if toks[openIdx].endLine == tk.startLine {
				hasCommentOrSemi := false
				for k := openIdx + 1; k < i; k++ {
					if toks[k].kind == lexer.KindLineComment || toks[k].kind == lexer.KindBlockComment ||
						(toks[k].kind == lexer.KindPunct && toks[k].text == ";") {
						hasCommentOrSemi = true
						break
					}
				}
				if !hasCommentOrSemi {
					braceInline[openIdx] = true
					braceInline[i] = true
				}
			}
		}
	}

	// Precompute which '(' tokens open an RPC parameter/return list vs custom option extension.
	// Also track whether '[' option lists are multiline in source.
	bracketMultiline := make(map[int]bool)
	var brStack []int
	for i, tk := range toks {
		if tk.kind == lexer.KindPunct && tk.text == "[" {
			brStack = append(brStack, i)
		} else if tk.kind == lexer.KindPunct && tk.text == "]" && len(brStack) > 0 {
			openIdx := brStack[len(brStack)-1]
			brStack = brStack[:len(brStack)-1]
			if tk.startLine > toks[openIdx].endLine {
				bracketMultiline[openIdx] = true
				bracketMultiline[i] = true
			}
		}
	}

	var out bytes.Buffer
	out.Grow(len(src) + len(src)/8)

	depth := 0
	atLineStart := true
	prevCodeIdx := -1
	inMapAngle := 0
	parenDepth := 0
	bracketDepth := 0
	var multilineBrStack []bool

	writeIndent := func(d int) {
		for k := 0; k < d; k++ {
			out.WriteString(indentUnit)
		}
	}
	writeNewline := func() {
		out.WriteByte('\n')
		atLineStart = true
	}

	for i := 0; i < n; i++ {
		tk := toks[i]
		isComment := tk.kind == lexer.KindLineComment || tk.kind == lexer.KindBlockComment
		origNewlines := 0
		if i > 0 {
			origNewlines = tk.startLine - toks[i-1].endLine
		}

		if isComment {
			if i > 0 && origNewlines == 0 && !atLineStart {
				out.WriteByte(' ')
				out.WriteString(tk.text)
				if tk.kind == lexer.KindLineComment {
					writeNewline()
				}
				continue
			}
			if !atLineStart {
				writeNewline()
			}
			if i > 0 && origNewlines >= 2 && !isOpenBraceTok(toks[i-1]) {
				out.WriteByte('\n')
			}
			writeIndent(depth)
			out.WriteString(tk.text)
			writeNewline()
			continue
		}

		// Handle closing delimiters that dedent before printing.
		if tk.kind == lexer.KindPunct && tk.text == "}" {
			openIdx := matchBrace[i]
			if braceEmpty[openIdx] {
				out.WriteString("}")
				atLineStart = false
			} else if braceInline[openIdx] {
				out.WriteString(" }")
				atLineStart = false
			} else {
				if depth > 0 {
					depth--
				}
				if !atLineStart {
					writeNewline()
				}
				writeIndent(depth)
				out.WriteString("}")
				atLineStart = false
			}
			prevCodeIdx = i
			if !braceInline[openIdx] && !nextNonCommentIsAny(toks, i+1, ";", ",", "]", ")", "}") && !nextIsSameLineComment(toks, i) {
				writeNewline()
			}
			continue
		}

		if tk.kind == lexer.KindPunct && tk.text == "]" {
			isML := false
			if len(multilineBrStack) > 0 {
				isML = multilineBrStack[len(multilineBrStack)-1]
				multilineBrStack = multilineBrStack[:len(multilineBrStack)-1]
			}
			if bracketDepth > 0 {
				bracketDepth--
			}
			if isML {
				if depth > 0 {
					depth--
				}
				if !atLineStart {
					writeNewline()
				}
				writeIndent(depth)
			}
			out.WriteByte(']')
			atLineStart = false
			prevCodeIdx = i
			continue
		}

		// Decide line breaks before this code token.
		if i > 0 && atLineStart {
			if origNewlines >= 2 && prevCodeIdx >= 0 && !isOpenBraceTok(toks[prevCodeIdx]) && !isCommentTok(toks[i-1]) {
				out.WriteByte('\n')
			}
			writeIndent(depth)
		} else if i > 0 {
			// Check for multi-line string concatenation or multi-line aggregate/bracket fields.
			if tk.kind == lexer.KindString && toks[i-1].kind == lexer.KindString && origNewlines >= 1 {
				writeNewline()
				writeIndent(depth + 1)
			} else if shouldBreakBeforeToken(toks, i, prevCodeIdx, origNewlines, depth, parenDepth, bracketDepth, multilineBrStack) {
				writeNewline()
				if origNewlines >= 2 && !isOpenBraceTok(toks[i-1]) {
					out.WriteByte('\n')
				}
				writeIndent(depth)
			} else if needsSpaceBetween(toks, prevCodeIdx, i, inMapAngle) {
				out.WriteByte(' ')
			}
		}

		// Emit the token itself and update delimiter state.
		out.WriteString(tk.text)
		atLineStart = false

		if tk.kind == lexer.KindPunct {
			switch tk.text {
			case "{":
				if braceEmpty[i] {
					// Next token is '}'; keep on same line.
				} else if braceInline[i] {
					out.WriteByte(' ')
				} else {
					depth++
					if !nextIsSameLineComment(toks, i) {
						writeNewline()
					}
				}
			case ";":
				if !nextIsSameLineComment(toks, i) && i+1 < n {
					writeNewline()
				}
			case "[":
				bracketDepth++
				isML := bracketMultiline[i]
				multilineBrStack = append(multilineBrStack, isML)
				if isML {
					depth++
					if !nextIsSameLineComment(toks, i) {
						writeNewline()
					}
				}
			case "(":
				parenDepth++
			case ")":
				if parenDepth > 0 {
					parenDepth--
				}
			case "<":
				if prevCodeIdx >= 0 && toks[prevCodeIdx].kind == lexer.KindIdent && toks[prevCodeIdx].text == "map" {
					inMapAngle++
				} else if inMapAngle > 0 {
					inMapAngle++
				}
			case ">":
				if inMapAngle > 0 {
					inMapAngle--
				}
			}
		}

		prevCodeIdx = i
	}

	if out.Len() > 0 && out.Bytes()[out.Len()-1] != '\n' {
		out.WriteByte('\n')
	}

	formatted := out.Bytes()
	if err := verifyFormatPreservesTokens(src, ts, formatted); err != nil {
		return nil, err
	}
	return formatted, nil
}

func isOpenBraceTok(tk fmtTok) bool {
	return tk.kind == lexer.KindPunct && tk.text == "{"
}

func isCommentTok(tk fmtTok) bool {
	return tk.kind == lexer.KindLineComment || tk.kind == lexer.KindBlockComment
}

func nextIsSameLineComment(toks []fmtTok, idx int) bool {
	if idx+1 >= len(toks) {
		return false
	}
	next := toks[idx+1]
	return (next.kind == lexer.KindLineComment || next.kind == lexer.KindBlockComment) && next.startLine == toks[idx].endLine
}

func nextNonCommentIsAny(toks []fmtTok, start int, targets ...string) bool {
	for i := start; i < len(toks); i++ {
		if toks[i].kind == lexer.KindLineComment || toks[i].kind == lexer.KindBlockComment {
			continue
		}
		if toks[i].kind == lexer.KindPunct {
			for _, t := range targets {
				if toks[i].text == t {
					return true
				}
			}
		}
		return false
	}
	return false
}

func shouldBreakBeforeToken(toks []fmtTok, i, prevCodeIdx, origNewlines, depth, parenDepth, bracketDepth int, mlBr []bool) bool {
	if origNewlines <= 0 || prevCodeIdx < 0 {
		return false
	}
	prev := toks[prevCodeIdx]
	// Inside multiline option brackets [...], break after comma.
	if bracketDepth > 0 && len(mlBr) > 0 && mlBr[len(mlBr)-1] {
		if prev.kind == lexer.KindPunct && prev.text == "," {
			return true
		}
	}
	// Inside multiline aggregate option blocks {...}, each field starts on a new line when original had newline.
	if depth > 0 && parenDepth == 0 && bracketDepth == 0 {
		if prev.kind == lexer.KindPunct && (prev.text == "," || prev.text == "}") {
			return true
		}
		if prev.kind == lexer.KindString || prev.kind == lexer.KindInt || prev.kind == lexer.KindFloat || prev.kind == lexer.KindIdent {
			// Aggregate field without trailing comma (e.g., `post: "/v1"\nbody: "*"`)
			if toks[i].kind == lexer.KindIdent || (toks[i].kind == lexer.KindPunct && toks[i].text == "[") {
				if i+1 < len(toks) && toks[i+1].kind == lexer.KindPunct && (toks[i+1].text == ":" || toks[i+1].text == "{") {
					return true
				}
			}
		}
	}
	return false
}

func needsSpaceBetween(toks []fmtTok, prevIdx, curIdx, inMapAngle int) bool {
	if prevIdx < 0 {
		return false
	}
	prev := toks[prevIdx]
	cur := toks[curIdx]

	// No space immediately after opening delimiters or before closing delimiters.
	if prev.kind == lexer.KindPunct {
		switch prev.text {
		case "(", "[", "<", ".", "/":
			return false
		case "{":
			return false
		case "-", "+":
			// Unary sign before numeric literal.
			if cur.kind == lexer.KindInt || cur.kind == lexer.KindFloat {
				return false
			}
		}
	}
	if cur.kind == lexer.KindPunct {
		switch cur.text {
		case ";", ",", ")", "]", ">", ":":
			return false
		case "<":
			if prev.kind == lexer.KindIdent && prev.text == "map" {
				return false
			}
			if inMapAngle > 0 {
				return false
			}
		case ".":
			// Keep dotted names together: foo.Bar, (ext).field, but keep space before leading-dot types:
			// `optional .foo.Bar`, `returns (.foo.Bar)`, `= .foo.Bar`, `, .foo.Bar`, `extend .foo.Bar`.
			if prev.kind == lexer.KindIdent {
				switch prev.text {
				case "optional", "repeated", "required", "extend", "stream", "returns", "option", "package":
					return true
				default:
					return false
				}
			}
			if prev.kind == lexer.KindPunct && (prev.text == ")" || prev.text == "]") {
				return false
			}
			return true
		case "(":
			// No space in `rpc GetUser(Req)`, space in `option (ext)` and `returns (Resp)`.
			if prev.kind == lexer.KindIdent {
				if prev.text == "option" || prev.text == "returns" {
					return true
				}
				return false
			}
			if prev.kind == lexer.KindPunct && (prev.text == "=" || prev.text == "," || prev.text == ":") {
				return true
			}
			return false
		case "[":
			return true
		case "{":
			return true
		}
	}

	return true
}

func verifyFormatPreservesTokens(orig []byte, origTS *lexer.TokenStream, formatted []byte) error {
	newTS := lexer.NewTokenStream(origTS.Len(), len(origTS.Lines)+2)
	if err := lexer.Lex(formatted, newTS); err != nil {
		return fmt.Errorf("formatted output lex check failed: %w", err)
	}

	var origCode, newCode []int
	origComments, newComments := 0, 0
	for i := 0; i < origTS.Len(); i++ {
		if origTS.Kinds[i] == lexer.KindLineComment || origTS.Kinds[i] == lexer.KindBlockComment {
			origComments++
		} else {
			origCode = append(origCode, i)
		}
	}
	for i := 0; i < newTS.Len(); i++ {
		if newTS.Kinds[i] == lexer.KindLineComment || newTS.Kinds[i] == lexer.KindBlockComment {
			newComments++
		} else {
			newCode = append(newCode, i)
		}
	}
	if origComments != newComments || len(origCode) != len(newCode) {
		return fmt.Errorf("formatter token preservation check failed (code %d!=%d, comments %d!=%d)", len(origCode), len(newCode), origComments, newComments)
	}
	for k := range origCode {
		oi := origCode[k]
		ni := newCode[k]
		if origTS.Kinds[oi] != newTS.Kinds[ni] {
			return fmt.Errorf("formatter token kind mismatch at index %d", k)
		}
		ob := orig[origTS.Starts[oi] : origTS.Starts[oi]+origTS.Lens[oi]]
		nb := formatted[newTS.Starts[ni] : newTS.Starts[ni]+newTS.Lens[ni]]
		if !bytes.Equal(ob, nb) {
			return fmt.Errorf("formatter token text mismatch at index %d: %q != %q", k, ob, nb)
		}
	}
	return nil
}
