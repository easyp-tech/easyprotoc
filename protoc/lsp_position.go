package protoc

import (
	"sort"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/easyp-tech/easyprotoc/parser"
)

// LSPPosition represents a zero-based line and UTF-16 code unit character offset.
type LSPPosition struct {
	Line      int
	Character int
}

// LSPRange represents a half-open source range [Start, End).
type LSPRange struct {
	Start LSPPosition
	End   LSPPosition
}

// LSPLocation identifies a source range inside a canonical proto file path.
type LSPLocation struct {
	Path  string
	Range LSPRange
}

// LSPDiagnostic represents a compiler diagnostic with an LSP source range.
type LSPDiagnostic struct {
	Path    string
	Range   LSPRange
	Message string
	IsWarn  bool
}

// LSPHover holds Markdown documentation and the highlighted source range.
type LSPHover struct {
	Markdown string
	Range    LSPRange
}

// LSPSymbolKind matches standard LSP SymbolKind integer values.
type LSPSymbolKind uint8

const (
	LSPSymbolPackage    LSPSymbolKind = 4
	LSPSymbolClass      LSPSymbolKind = 5
	LSPSymbolMethod     LSPSymbolKind = 6
	LSPSymbolProperty   LSPSymbolKind = 7
	LSPSymbolField      LSPSymbolKind = 8
	LSPSymbolEnum       LSPSymbolKind = 10
	LSPSymbolInterface  LSPSymbolKind = 11
	LSPSymbolEnumMember LSPSymbolKind = 22
	LSPSymbolStruct     LSPSymbolKind = 23
)

// LSPDocumentSymbol represents a hierarchical symbol entry in a proto file.
type LSPDocumentSymbol struct {
	Name           string
	Detail         string
	Kind           LSPSymbolKind
	Range          LSPRange
	SelectionRange LSPRange
	Children       []LSPDocumentSymbol
}

type lineIndex struct {
	starts []uint32
}

func buildLineIndex(src []byte) *lineIndex {
	starts := make([]uint32, 1, len(src)/32+1)
	starts[0] = 0
	for i, b := range src {
		if b == '\n' {
			starts = append(starts, uint32(i+1))
		}
	}
	return &lineIndex{starts: starts}
}

func (li *lineIndex) offsetToPosition(src []byte, offset uint32) LSPPosition {
	if len(src) == 0 {
		return LSPPosition{}
	}
	if int(offset) > len(src) {
		offset = uint32(len(src))
	}
	line := sort.Search(len(li.starts), func(i int) bool {
		return li.starts[i] > offset
	}) - 1
	if line < 0 {
		line = 0
	}
	lineStart := li.starts[line]
	return LSPPosition{
		Line:      line,
		Character: utf16Len(src[lineStart:offset]),
	}
}

func (li *lineIndex) positionToOffset(src []byte, pos LSPPosition) uint32 {
	if len(src) == 0 || pos.Line < 0 {
		return 0
	}
	if pos.Line >= len(li.starts) {
		return uint32(len(src))
	}
	lineStart := int(li.starts[pos.Line])
	lineEnd := len(src)
	if pos.Line+1 < len(li.starts) {
		lineEnd = int(li.starts[pos.Line+1])
		if lineEnd > lineStart && src[lineEnd-1] == '\n' {
			lineEnd--
		}
		if lineEnd > lineStart && src[lineEnd-1] == '\r' {
			lineEnd--
		}
	}
	if pos.Character <= 0 {
		return uint32(lineStart)
	}
	cur := lineStart
	utf16Col := 0
	for cur < lineEnd && utf16Col < pos.Character {
		r, size := utf8.DecodeRune(src[cur:lineEnd])
		if size <= 0 {
			break
		}
		units := utf16.RuneLen(r)
		if units < 0 {
			units = 1
		}
		if utf16Col+units > pos.Character {
			break
		}
		utf16Col += units
		cur += size
	}
	return uint32(cur)
}

func (li *lineIndex) spanToRange(src []byte, span parser.TextSpan) LSPRange {
	if span.IsEmpty() {
		pos := li.offsetToPosition(src, span.Start)
		return LSPRange{Start: pos, End: pos}
	}
	return LSPRange{
		Start: li.offsetToPosition(src, span.Start),
		End:   li.offsetToPosition(src, span.End),
	}
}

func (li *lineIndex) diagToRange(src []byte, line1, col1 int) LSPRange {
	if len(src) == 0 || line1 <= 0 {
		return LSPRange{}
	}
	lineIdx := line1 - 1
	if lineIdx >= len(li.starts) {
		pos := li.offsetToPosition(src, uint32(len(src)))
		return LSPRange{Start: pos, End: pos}
	}
	lineStart := int(li.starts[lineIdx])
	lineEnd := len(src)
	if lineIdx+1 < len(li.starts) {
		lineEnd = int(li.starts[lineIdx+1])
		if lineEnd > lineStart && src[lineEnd-1] == '\n' {
			lineEnd--
		}
		if lineEnd > lineStart && src[lineEnd-1] == '\r' {
			lineEnd--
		}
	}
	// Parser diagnostics report 1-based columns with 8-space tab stops.
	targetTabCol := col1 - 1
	if targetTabCol < 0 {
		targetTabCol = 0
	}
	byteOff := lineStart
	tabCol := 0
	for byteOff < lineEnd && tabCol < targetTabCol {
		b := src[byteOff]
		if b == '\t' {
			tabCol = (tabCol/8 + 1) * 8
			byteOff++
		} else {
			_, size := utf8.DecodeRune(src[byteOff:lineEnd])
			if size <= 0 {
				break
			}
			tabCol += size
			byteOff += size
		}
	}
	endOff := tokenEndOffset(src, byteOff, lineEnd)
	return LSPRange{
		Start: li.offsetToPosition(src, uint32(byteOff)),
		End:   li.offsetToPosition(src, uint32(endOff)),
	}
}

func tokenEndOffset(src []byte, start, lineEnd int) int {
	if start >= lineEnd {
		return lineEnd
	}
	b := src[start]
	if isIdentStart(b) || b == '.' {
		end := start + 1
		for end < lineEnd && (isIdentPart(src[end]) || src[end] == '.') {
			end++
		}
		return end
	}
	if b == '"' || b == '\'' {
		quote := b
		end := start + 1
		for end < lineEnd {
			if src[end] == '\\' && end+1 < lineEnd {
				end += 2
				continue
			}
			if src[end] == quote {
				return end + 1
			}
			end++
		}
		return lineEnd
	}
	if b >= '0' && b <= '9' {
		end := start + 1
		for end < lineEnd && isIdentPart(src[end]) {
			end++
		}
		return end
	}
	_, size := utf8.DecodeRune(src[start:lineEnd])
	if size <= 0 {
		return start
	}
	return start + size
}

func isIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isIdentPart(b byte) bool {
	return isIdentStart(b) || (b >= '0' && b <= '9')
}

func utf16Len(b []byte) int {
	units := 0
	for len(b) > 0 {
		if b[0] < utf8.RuneSelf {
			units++
			b = b[1:]
			continue
		}
		r, size := utf8.DecodeRune(b)
		if size <= 0 {
			break
		}
		n := utf16.RuneLen(r)
		if n < 0 {
			n = 1
		}
		units += n
		b = b[size:]
	}
	return units
}

// ByteOffsetToPosition converts a byte offset within src into an LSP UTF-16 position.
func ByteOffsetToPosition(src []byte, offset uint32) LSPPosition {
	return buildLineIndex(src).offsetToPosition(src, offset)
}

// PositionToByteOffset converts an LSP UTF-16 position into a byte offset within src.
func PositionToByteOffset(src []byte, pos LSPPosition) uint32 {
	return buildLineIndex(src).positionToOffset(src, pos)
}

func origSource(ast *parser.ASTFile) []byte {
	if ast == nil {
		return nil
	}
	if ast.SrcLen > 0 && int(ast.SrcLen) <= len(ast.Src) {
		return ast.Src[:ast.SrcLen]
	}
	return ast.Src
}
