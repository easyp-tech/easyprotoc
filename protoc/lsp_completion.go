package protoc

import (
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/easyp-tech/easyprotoc/internal/linker"
	"github.com/easyp-tech/easyprotoc/lexer"
	"github.com/easyp-tech/easyprotoc/parser"
	"github.com/easyp-tech/easyprotoc/protoc/wkt"
)

// LSPCompletionKind matches standard LSP CompletionItemKind integer values.
type LSPCompletionKind uint8

const (
	LSPCompletionText       LSPCompletionKind = 1
	LSPCompletionMethod     LSPCompletionKind = 2
	LSPCompletionField      LSPCompletionKind = 5
	LSPCompletionClass      LSPCompletionKind = 7
	LSPCompletionInterface  LSPCompletionKind = 8
	LSPCompletionModule     LSPCompletionKind = 9
	LSPCompletionProperty   LSPCompletionKind = 10
	LSPCompletionEnum       LSPCompletionKind = 13
	LSPCompletionKeyword    LSPCompletionKind = 14
	LSPCompletionFile       LSPCompletionKind = 17
	LSPCompletionEnumMember LSPCompletionKind = 20
	LSPCompletionStruct     LSPCompletionKind = 22
)

// LSPTextEdit represents a source text replacement over Range.
type LSPTextEdit struct {
	Range   LSPRange
	NewText string
}

// LSPCompletionItem represents a completion suggestion returned by CompleteAt.
type LSPCompletionItem struct {
	Label         string
	Kind          LSPCompletionKind
	Detail        string
	Documentation string
	InsertText    string
	SortText      string
	TextEdit      *LSPTextEdit
}

var (
	wktPathsOnce sync.Once
	wktPathsList []string
)

func standardWKTPaths() []string {
	wktPathsOnce.Do(func() {
		_ = fs.WalkDir(wkt.FS, ".", func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".proto") {
				return nil
			}
			wktPathsList = append(wktPathsList, path)
			return nil
		})
		sort.Strings(wktPathsList)
	})
	return wktPathsList
}

var protoScalarTypes = []string{
	"string", "int32", "int64", "bool", "bytes",
	"uint32", "uint64", "sint32", "sint64",
	"fixed32", "fixed64", "sfixed32", "sfixed64",
	"double", "float",
}

var protoMapKeyTypes = []string{
	"string", "int32", "int64", "uint32", "uint64",
	"sint32", "sint64", "fixed32", "fixed64",
	"sfixed32", "sfixed64", "bool",
}

type blockFrame struct {
	kind string // "message", "enum", "service", "oneof", "extend", "rpc", "aggregate"
	name string
}

// CompleteAt returns context-aware completion candidates at pos inside canonicalPath.
// extraImportPaths may supply additional workspace or dependency .proto paths for import completion.
func (s *LSPSession) CompleteAt(canonicalPath string, pos LSPPosition, extraImportPaths []string) []LSPCompletionItem {
	s.mu.Lock()
	defer s.mu.Unlock()

	clean := normalizeCanonical(canonicalPath)
	rawSrc, hasRaw := s.rawSrc[clean]
	fileID, ast, astSrc, hasAST := s.lookupASTLocked(clean)
	if !hasRaw {
		if !hasAST {
			return nil
		}
		rawSrc = astSrc
	}

	li := s.getLineIndexLocked(clean, rawSrc)
	offset := li.positionToOffset(rawSrc, pos)
	if int(offset) > len(rawSrc) {
		offset = uint32(len(rawSrc))
	}

	lineStart := uint32(0)
	if pos.Line >= 0 && pos.Line < len(li.starts) {
		lineStart = li.starts[pos.Line]
	}
	lineEnd := uint32(len(rawSrc))
	if pos.Line >= 0 && pos.Line+1 < len(li.starts) {
		lineEnd = li.starts[pos.Line+1]
	}
	linePrefix := string(rawSrc[lineStart:offset])
	lineSuffix := string(rawSrc[offset:lineEnd])

	// 1. Import path completion: import "..." / import public "..." / import weak "..."
	if prefix, quoteStart, ok := matchImportCompletion(linePrefix); ok {
		return s.completeImportsLocked(clean, rawSrc, li, lineStart+uint32(quoteStart), offset, prefix, extraImportPaths)
	}

	// Lex source up to cursor to determine enclosing block, package, and trailing context.
	prefixBytes := rawSrc[:offset]
	ts := lexer.NewTokenStream(len(prefixBytes)/16+8, len(prefixBytes)/64+8)
	_ = lexer.Lex(prefixBytes, ts)

	pkg, stack := analyzeBlockContext(prefixBytes, ts)
	if pkg == "" && hasAST {
		pkg = ast.Package.String(ast.Src)
	}
	enclosingKind := "top"
	enclosingScope := pkg
	for _, fr := range stack {
		enclosingKind = fr.kind
		if (fr.kind == "message" || fr.kind == "enum" || fr.kind == "service") && fr.name != "" {
			enclosingScope = joinFullName(enclosingScope, fr.name)
		}
	}

	// 2. Field or enum tag number completion after '=' (outside option brackets [...]).
	if (enclosingKind == "message" || enclosingKind == "oneof" || enclosingKind == "extend" || enclosingKind == "enum") &&
		!insideOpenBracket(linePrefix) {
		if typedDigits, eqOK := matchTagNumberContext(linePrefix); eqOK {
			return s.completeTagNumberLocked(ast, hasAST, enclosingKind, enclosingScope, prefixBytes, ts, typedDigits, lineSuffix)
		}
	}

	// 3. Option name completion: "option ..." or inside "[ ... ]"
	if optPrefix, hasParen, optScope, ok := matchOptionContext(linePrefix, enclosingKind); ok {
		return s.completeOptionsLocked(fileID, hasAST, pkg, optScope, optPrefix, hasParen)
	}

	// 4. RPC input/output message completion: rpc Name(|) returns (|)
	if enclosingKind == "service" {
		if typePrefix, atStartOfParen, ok := matchRPCTypeContext(linePrefix); ok {
			items := s.completeTypesLocked(fileID, hasAST, pkg, enclosingScope, typePrefix, true, false)
			if atStartOfParen && strings.HasPrefix("stream", strings.ToLower(typePrefix)) {
				items = append(items, LSPCompletionItem{
					Label:      "stream",
					Kind:       LSPCompletionKeyword,
					Detail:     "streaming RPC type modifier",
					InsertText: "stream ",
					SortText:   "0100_stream",
				})
			}
			return items
		}
	}

	// 5. Extend target message completion: extend |
	if typePrefix, ok := matchExtendContext(linePrefix); ok {
		return s.completeTypesLocked(fileID, hasAST, pkg, enclosingScope, typePrefix, true, false)
	}

	// 6. Map key or value type completion: map<| or map<K, |
	if keyPrefix, isKey, ok := matchMapTypeContext(linePrefix); ok {
		if isKey {
			return filterScalarCompletions(protoMapKeyTypes, keyPrefix)
		}
		return s.completeTypesLocked(fileID, hasAST, pkg, enclosingScope, keyPrefix, false, true)
	}

	// 7. Block keywords and field types based on enclosing scope.
	typedIdent := trailingQualifiedIdent(linePrefix)
	switch enclosingKind {
	case "top":
		return filterKeywordCompletions(topLevelKeywords(), typedIdent)
	case "service":
		return filterKeywordCompletions(serviceKeywords(), typedIdent)
	case "enum":
		return filterKeywordCompletions(enumKeywords(), typedIdent)
	case "message", "oneof", "extend":
		trimmed := strings.TrimSpace(linePrefix)
		if isFieldTypePosition(trimmed) {
			items := s.completeTypesLocked(fileID, hasAST, pkg, enclosingScope, typedIdent, false, true)
			if !strings.Contains(trimmed, " ") && !strings.Contains(typedIdent, ".") {
				items = append(items, filterKeywordCompletions(messageKeywords(enclosingKind), typedIdent)...)
			}
			return items
		}
		return filterKeywordCompletions(messageKeywords(enclosingKind), typedIdent)
	default:
		return nil
	}
}

func (s *LSPSession) completeImportsLocked(selfPath string, src []byte, li *lineIndex, startOff, endOff uint32, prefix string, extra []string) []LSPCompletionItem {
	seen := make(map[string]bool)
	candidates := make([]string, 0, len(extra)+32)
	add := func(p string) {
		clean := normalizeCanonical(p)
		if clean == "" || clean == selfPath || seen[clean] {
			return
		}
		seen[clean] = true
		candidates = append(candidates, clean)
	}
	if s.symTable != nil {
		for p, id := range s.symTable.FileIDs {
			if int(id) < len(s.symTable.Files) && s.symTable.Files[id] != nil {
				add(p)
			}
		}
	}
	for _, p := range standardWKTPaths() {
		add(p)
	}
	for _, p := range extra {
		add(p)
	}
	sort.Strings(candidates)

	editRange := LSPRange{
		Start: li.offsetToPosition(src, startOff),
		End:   li.offsetToPosition(src, endOff),
	}
	lowerPrefix := strings.ToLower(prefix)
	var items []LSPCompletionItem
	for _, p := range candidates {
		lowerP := strings.ToLower(p)
		if lowerPrefix != "" && !strings.Contains(lowerP, lowerPrefix) {
			continue
		}
		rank := "1_"
		if strings.HasPrefix(lowerP, lowerPrefix) {
			rank = "0_"
		}
		items = append(items, LSPCompletionItem{
			Label:    p,
			Kind:     LSPCompletionFile,
			Detail:   "proto import",
			SortText: rank + p,
			TextEdit: &LSPTextEdit{
				Range:   editRange,
				NewText: p,
			},
		})
	}
	return items
}

func (s *LSPSession) completeTagNumberLocked(
	ast *parser.ASTFile,
	hasAST bool,
	enclosingKind string,
	enclosingScope string,
	prefixBytes []byte,
	ts *lexer.TokenStream,
	typedDigits string,
	lineSuffix string,
) []LSPCompletionItem {
	used := make(map[int32]bool)
	var reserved []parser.ReservedRangeNode
	maxTag := int32(0)
	hasAny := false

	if hasAST && s.symTable != nil {
		if sym := s.symbolByNameLocked(enclosingScope); sym != nil && int(sym.FileID) < len(s.symTable.Files) && s.symTable.Files[sym.FileID] == ast {
			switch sym.Kind {
			case linker.SymMessage:
				if int(sym.NodeIndex) < len(ast.Messages) {
					m := &ast.Messages[sym.NodeIndex]
					for fi := m.Fields.Start; fi < m.Fields.End(); fi++ {
						n := ast.Fields[ast.ChildIndices[fi]].Number
						used[n] = true
						hasAny = true
						if n > maxTag {
							maxTag = n
						}
					}
					for ri := m.ReservedRanges.Start; ri < m.ReservedRanges.End(); ri++ {
						rr := ast.ReservedRanges[ast.ChildIndices[ri]]
						reserved = append(reserved, rr)
					}
				}
			case linker.SymEnum:
				if int(sym.NodeIndex) < len(ast.Enums) {
					en := &ast.Enums[sym.NodeIndex]
					for vi := en.Values.Start; vi < en.Values.End(); vi++ {
						n := ast.EnumValues[ast.ChildIndices[vi]].Number
						used[n] = true
						hasAny = true
						if n > maxTag {
							maxTag = n
						}
					}
					for ri := en.ReservedRanges.Start; ri < en.ReservedRanges.End(); ri++ {
						rr := ast.ReservedRanges[ast.ChildIndices[ri]]
						reserved = append(reserved, rr)
					}
				}
			}
		}
	}

	// Also scan tag integers already typed in the live current block after '='.
	for _, n := range scanCurrentBlockTags(prefixBytes, ts) {
		used[n] = true
		hasAny = true
		if n > maxTag {
			maxTag = n
		}
	}

	next := int32(1)
	if enclosingKind == "enum" {
		if !hasAny {
			next = 0
		} else {
			next = maxTag + 1
		}
	} else if hasAny {
		next = maxTag + 1
	}

	isReserved := func(n int32) bool {
		if enclosingKind != "enum" && n >= 19000 && n <= 19999 {
			return true
		}
		if used[n] {
			return true
		}
		for _, rr := range reserved {
			if enclosingKind == "enum" {
				if n >= rr.Start && n <= rr.End {
					return true
				}
			} else {
				if n >= rr.Start && n < rr.End {
					return true
				}
			}
		}
		return false
	}
	for isReserved(next) {
		next++
		if enclosingKind != "enum" && next >= 19000 && next <= 19999 {
			next = 20000
		}
	}

	numStr := strconv.FormatInt(int64(next), 10)
	if typedDigits != "" && !strings.HasPrefix(numStr, typedDigits) {
		return nil
	}
	insertText := numStr
	if !strings.HasPrefix(strings.TrimSpace(lineSuffix), ";") {
		insertText = numStr + ";"
	}
	return []LSPCompletionItem{{
		Label:      numStr,
		Kind:       LSPCompletionField,
		Detail:     "next available tag number",
		InsertText: insertText,
		SortText:   "0000_" + numStr,
	}}
}

func (s *LSPSession) completeOptionsLocked(fileID uint32, hasAST bool, pkg, optScope, prefix string, hasParen bool) []LSPCompletionItem {
	type optDef struct {
		name   string
		detail string
	}
	var builtins []optDef
	var targetExtendee string
	switch optScope {
	case "top":
		targetExtendee = ".google.protobuf.FileOptions"
		builtins = []optDef{
			{"go_package", "string (FileOptions)"},
			{"java_package", "string (FileOptions)"},
			{"java_multiple_files", "bool (FileOptions)"},
			{"java_outer_classname", "string (FileOptions)"},
			{"optimize_for", "OptimizeMode (FileOptions)"},
			{"deprecated", "bool (FileOptions)"},
			{"csharp_namespace", "string (FileOptions)"},
			{"objc_class_prefix", "string (FileOptions)"},
			{"php_namespace", "string (FileOptions)"},
			{"ruby_package", "string (FileOptions)"},
		}
	case "message":
		targetExtendee = ".google.protobuf.MessageOptions"
		builtins = []optDef{
			{"deprecated", "bool (MessageOptions)"},
			{"map_entry", "bool (MessageOptions)"},
			{"no_standard_descriptor_accessor", "bool (MessageOptions)"},
		}
	case "field":
		targetExtendee = ".google.protobuf.FieldOptions"
		builtins = []optDef{
			{"deprecated", "bool (FieldOptions)"},
			{"json_name", "string (FieldOptions)"},
			{"packed", "bool (FieldOptions)"},
			{"jstype", "JSType (FieldOptions)"},
			{"lazy", "bool (FieldOptions)"},
		}
	case "enum":
		targetExtendee = ".google.protobuf.EnumOptions"
		builtins = []optDef{
			{"allow_alias", "bool (EnumOptions)"},
			{"deprecated", "bool (EnumOptions)"},
		}
	case "enum_value":
		targetExtendee = ".google.protobuf.EnumValueOptions"
		builtins = []optDef{
			{"deprecated", "bool (EnumValueOptions)"},
		}
	case "service":
		targetExtendee = ".google.protobuf.ServiceOptions"
		builtins = []optDef{
			{"deprecated", "bool (ServiceOptions)"},
		}
	case "method":
		targetExtendee = ".google.protobuf.MethodOptions"
		builtins = []optDef{
			{"deprecated", "bool (MethodOptions)"},
			{"idempotency_level", "IdempotencyLevel (MethodOptions)"},
		}
	}

	lowerPrefix := strings.ToLower(prefix)
	var items []LSPCompletionItem
	if !hasParen {
		for _, b := range builtins {
			if lowerPrefix != "" && !strings.HasPrefix(strings.ToLower(b.name), lowerPrefix) {
				continue
			}
			items = append(items, LSPCompletionItem{
				Label:      b.name,
				Kind:       LSPCompletionProperty,
				Detail:     b.detail,
				InsertText: b.name + " = ",
				SortText:   "0_" + b.name,
			})
		}
	}

	// Custom extensions extending targetExtendee visible to fileID.
	if hasAST && s.symTable != nil && targetExtendee != "" {
		seen := make(map[string]bool)
		for i := range s.symTable.Symbols {
			sym := &s.symTable.Symbols[i]
			if sym.Kind != linker.SymExtension || sym.FullName == "" || sym.Extendee != targetExtendee {
				continue
			}
			if !s.symTable.Vis.IsVisible(fileID, sym.FileID) {
				continue
			}
			name := qualifyForScope(sym.FullName, pkg)
			if seen[name] {
				continue
			}
			seen[name] = true
			if lowerPrefix != "" && !strings.HasPrefix(strings.ToLower(name), lowerPrefix) && !strings.HasPrefix(strings.ToLower(sym.FullName), lowerPrefix) {
				continue
			}
			label := "(" + name + ")"
			insert := label
			if hasParen {
				insert = name + ")"
			}
			items = append(items, LSPCompletionItem{
				Label:         label,
				Kind:          LSPCompletionProperty,
				Detail:        displayTypeName(sym.TypeKind, sym.TypeName) + " extension",
				Documentation: s.symbolDocCommentLocked(sym),
				InsertText:    insert,
				SortText:      "1_" + name,
			})
		}
	}

	sort.Slice(items, func(i, j int) bool { return items[i].SortText < items[j].SortText })
	return items
}

func (s *LSPSession) completeTypesLocked(fileID uint32, hasAST bool, pkg, enclosingScope, typedPrefix string, messagesOnly, includeScalars bool) []LSPCompletionItem {
	var items []LSPCompletionItem
	lowerPrefix := strings.ToLower(strings.TrimPrefix(typedPrefix, "."))

	if includeScalars && !strings.Contains(typedPrefix, ".") {
		items = append(items, filterScalarCompletions(protoScalarTypes, typedPrefix)...)
		if lowerPrefix == "" || strings.HasPrefix("map", lowerPrefix) {
			items = append(items, LSPCompletionItem{
				Label:      "map",
				Kind:       LSPCompletionKeyword,
				Detail:     "map<KeyType, ValueType>",
				InsertText: "map<",
				SortText:   "2_map",
			})
		}
	}

	if !hasAST || s.symTable == nil {
		return items
	}

	hasDotPrefix := strings.HasSuffix(typedPrefix, ".")
	cleanPrefix := strings.TrimPrefix(typedPrefix, ".")
	seen := make(map[string]bool)

	for i := range s.symTable.Symbols {
		sym := &s.symTable.Symbols[i]
		if sym.FullName == "" {
			continue
		}
		if sym.Kind != linker.SymMessage && sym.Kind != linker.SymEnum {
			continue
		}
		if messagesOnly && sym.Kind != linker.SymMessage {
			continue
		}
		if !s.symTable.Vis.IsVisible(fileID, sym.FileID) {
			continue
		}
		if sym.Kind == linker.SymMessage && int(sym.FileID) < len(s.symTable.Files) {
			tf := s.symTable.Files[sym.FileID]
			if tf != nil && int(sym.NodeIndex) < len(tf.Messages) && tf.Messages[sym.NodeIndex].IsMapEntry {
				continue
			}
		}

		display := qualifyForScope(sym.FullName, enclosingScope)
		if display == sym.FullName {
			display = qualifyForScope(sym.FullName, pkg)
		}

		matched := false
		insert := display
		if hasDotPrefix {
			if strings.HasPrefix(sym.FullName, cleanPrefix) {
				matched = true
				insert = strings.TrimPrefix(sym.FullName, cleanPrefix)
				display = sym.FullName
			} else if strings.HasPrefix(display, cleanPrefix) {
				matched = true
				insert = strings.TrimPrefix(display, cleanPrefix)
			}
		} else if lowerPrefix == "" {
			matched = true
		} else if strings.HasPrefix(strings.ToLower(display), lowerPrefix) ||
			strings.HasPrefix(strings.ToLower(sym.FullName), lowerPrefix) ||
			strings.HasPrefix(strings.ToLower(sym.Name), lowerPrefix) {
			matched = true
		}
		if !matched || seen[sym.FullName] {
			continue
		}
		seen[sym.FullName] = true

		kind := LSPCompletionStruct
		detail := "message " + sym.FullName
		if sym.Kind == linker.SymEnum {
			kind = LSPCompletionEnum
			detail = "enum " + sym.FullName
		}

		rank := "1_"
		if sym.FileID == fileID {
			rank = "0_"
		}
		items = append(items, LSPCompletionItem{
			Label:         display,
			Kind:          kind,
			Detail:        detail,
			Documentation: s.symbolDocCommentLocked(sym),
			InsertText:    insert,
			SortText:      rank + display,
		})
	}

	sort.Slice(items, func(i, j int) bool { return items[i].SortText < items[j].SortText })
	return items
}

func (s *LSPSession) symbolDocCommentLocked(sym *linker.Symbol) string {
	if sym == nil || s.symTable == nil || int(sym.FileID) >= len(s.symTable.Files) {
		return ""
	}
	tf := s.symTable.Files[sym.FileID]
	if tf == nil {
		return ""
	}
	_, declSpan := symbolSpans(tf, sym)
	if declSpan.IsEmpty() {
		return ""
	}
	return extractDocComment(s.getCommentsLocked(tf.Path, tf), declSpan)
}

func qualifyForScope(fullName, scope string) string {
	if scope == "" {
		return fullName
	}
	prefix := scope + "."
	if strings.HasPrefix(fullName, prefix) {
		return strings.TrimPrefix(fullName, prefix)
	}
	return fullName
}

func filterScalarCompletions(scalars []string, prefix string) []LSPCompletionItem {
	lower := strings.ToLower(prefix)
	var out []LSPCompletionItem
	for _, sc := range scalars {
		if lower != "" && !strings.HasPrefix(sc, lower) {
			continue
		}
		out = append(out, LSPCompletionItem{
			Label:      sc,
			Kind:       LSPCompletionKeyword,
			Detail:     "scalar type",
			InsertText: sc,
			SortText:   "2_" + sc,
		})
	}
	return out
}

type kwDef struct {
	label  string
	insert string
	detail string
}

func topLevelKeywords() []kwDef {
	return []kwDef{
		{"syntax", `syntax = "proto3";`, "protobuf syntax declaration"},
		{"edition", `edition = "2023";`, "protobuf edition declaration"},
		{"package", "package ", "package declaration"},
		{"import", `import "";`, "import statement"},
		{"option", "option ", "file option"},
		{"message", "message ", "message declaration"},
		{"enum", "enum ", "enum declaration"},
		{"service", "service ", "service declaration"},
		{"extend", "extend ", "extension block"},
	}
}

func messageKeywords(kind string) []kwDef {
	kws := []kwDef{
		{"optional", "optional ", "optional field"},
		{"repeated", "repeated ", "repeated field"},
		{"option", "option ", "message option"},
	}
	if kind == "message" {
		kws = append(kws,
			kwDef{"oneof", "oneof ", "oneof block"},
			kwDef{"reserved", "reserved ", "reserved field numbers or names"},
			kwDef{"message", "message ", "nested message"},
			kwDef{"enum", "enum ", "nested enum"},
			kwDef{"extend", "extend ", "nested extension block"},
		)
	}
	return kws
}

func enumKeywords() []kwDef {
	return []kwDef{
		{"option", "option ", "enum option"},
		{"reserved", "reserved ", "reserved enum numbers or names"},
	}
}

func serviceKeywords() []kwDef {
	return []kwDef{
		{"rpc", "rpc ", "RPC method declaration"},
		{"option", "option ", "service option"},
	}
}

func filterKeywordCompletions(kws []kwDef, prefix string) []LSPCompletionItem {
	lower := strings.ToLower(prefix)
	var out []LSPCompletionItem
	for _, kw := range kws {
		if lower != "" && !strings.HasPrefix(kw.label, lower) {
			continue
		}
		out = append(out, LSPCompletionItem{
			Label:      kw.label,
			Kind:       LSPCompletionKeyword,
			Detail:     kw.detail,
			InsertText: kw.insert,
			SortText:   "3_" + kw.label,
		})
	}
	return out
}

func analyzeBlockContext(src []byte, ts *lexer.TokenStream) (pkg string, stack []blockFrame) {
	n := ts.Len()
	var pendingKind, pendingName string
	inPackage := false
	var pkgBuf strings.Builder

	for i := 0; i < n; i++ {
		k := ts.Kinds[i]
		if k == lexer.KindLineComment || k == lexer.KindBlockComment || k == lexer.KindError {
			continue
		}
		tok := string(src[ts.Starts[i] : ts.Starts[i]+ts.Lens[i]])

		if inPackage {
			if k == lexer.KindPunct && tok == ";" {
				pkg = pkgBuf.String()
				inPackage = false
			} else {
				pkgBuf.WriteString(tok)
			}
			continue
		}

		if k == lexer.KindIdent {
			switch tok {
			case "package":
				if len(stack) == 0 {
					inPackage = true
					pkgBuf.Reset()
				}
			case "message", "enum", "service", "oneof", "extend", "rpc":
				pendingKind = tok
				pendingName = ""
			default:
				if pendingKind != "" && pendingName == "" {
					pendingName = tok
				}
			}
			continue
		}

		if k == lexer.KindPunct {
			switch tok {
			case "{":
				kind := pendingKind
				name := pendingName
				if kind == "" {
					kind = "aggregate"
				}
				stack = append(stack, blockFrame{kind: kind, name: name})
				pendingKind = ""
				pendingName = ""
			case "}":
				if len(stack) > 0 {
					stack = stack[:len(stack)-1]
				}
				pendingKind = ""
				pendingName = ""
			case ";":
				pendingKind = ""
				pendingName = ""
			}
		}
	}
	return pkg, stack
}

func scanCurrentBlockTags(src []byte, ts *lexer.TokenStream) []int32 {
	n := ts.Len()
	// Find the token index of the innermost unclosed '{'.
	depth := 0
	openIdx := -1
	for i := n - 1; i >= 0; i-- {
		if ts.Kinds[i] != lexer.KindPunct || ts.Lens[i] != 1 {
			continue
		}
		b := src[ts.Starts[i]]
		if b == '}' {
			depth++
		} else if b == '{' {
			if depth == 0 {
				openIdx = i
				break
			}
			depth--
		}
	}
	if openIdx < 0 {
		return nil
	}
	var tags []int32
	subDepth := 0
	bracketDepth := 0
	prevEq := false
	for i := openIdx + 1; i < n; i++ {
		k := ts.Kinds[i]
		if k == lexer.KindLineComment || k == lexer.KindBlockComment || k == lexer.KindError {
			continue
		}
		if k == lexer.KindPunct && ts.Lens[i] == 1 {
			b := src[ts.Starts[i]]
			switch b {
			case '{':
				subDepth++
				prevEq = false
			case '}':
				subDepth--
				prevEq = false
			case '[':
				bracketDepth++
				prevEq = false
			case ']':
				if bracketDepth > 0 {
					bracketDepth--
				}
				prevEq = false
			case '=':
				prevEq = (subDepth == 0 && bracketDepth == 0)
			default:
				prevEq = false
			}
			continue
		}
		if prevEq && k == lexer.KindInt && subDepth == 0 && bracketDepth == 0 {
			tok := string(src[ts.Starts[i] : ts.Starts[i]+ts.Lens[i]])
			if v, err := strconv.ParseInt(tok, 0, 32); err == nil {
				tags = append(tags, int32(v))
			}
		}
		prevEq = false
	}
	return tags
}

func matchImportCompletion(linePrefix string) (prefix string, quoteContentStart int, ok bool) {
	trimmedLeft := strings.TrimLeft(linePrefix, " \t")
	indentLen := len(linePrefix) - len(trimmedLeft)
	if !strings.HasPrefix(trimmedLeft, "import") {
		return "", 0, false
	}
	rest := trimmedLeft[len("import"):]
	if len(rest) == 0 || (rest[0] != ' ' && rest[0] != '\t' && rest[0] != '"') {
		return "", 0, false
	}
	quoteIdx := strings.IndexByte(linePrefix[indentLen:], '"')
	if quoteIdx < 0 {
		return "", 0, false
	}
	afterQuote := linePrefix[indentLen+quoteIdx+1:]
	if strings.ContainsRune(afterQuote, '"') {
		return "", 0, false
	}
	return afterQuote, indentLen + quoteIdx + 1, true
}

func insideOpenBracket(linePrefix string) bool {
	depth := 0
	for i := 0; i < len(linePrefix); i++ {
		switch linePrefix[i] {
		case '[':
			depth++
		case ']':
			if depth > 0 {
				depth--
			}
		}
	}
	return depth > 0
}

func matchTagNumberContext(linePrefix string) (string, bool) {
	trimmed := strings.TrimSpace(linePrefix)
	if strings.HasPrefix(trimmed, "option ") || strings.HasPrefix(trimmed, "syntax") || strings.HasPrefix(trimmed, "edition") {
		return "", false
	}
	eq := strings.LastIndexByte(linePrefix, '=')
	if eq < 0 {
		return "", false
	}
	after := strings.TrimLeft(linePrefix[eq+1:], " \t")
	for i := 0; i < len(after); i++ {
		if after[i] < '0' || after[i] > '9' {
			return "", false
		}
	}
	before := strings.TrimSpace(linePrefix[:eq])
	if before == "" {
		return "", false
	}
	return after, true
}

func matchOptionContext(linePrefix, enclosingKind string) (prefix string, hasParen bool, optScope string, ok bool) {
	if insideOpenBracket(linePrefix) {
		lb := strings.LastIndexByte(linePrefix, '[')
		inside := linePrefix[lb+1:]
		if comma := strings.LastIndexByte(inside, ','); comma >= 0 {
			inside = inside[comma+1:]
		}
		if strings.ContainsRune(inside, '=') {
			return "", false, "", false
		}
		part := strings.TrimLeft(inside, " \t")
		if strings.HasPrefix(part, "(") {
			hasParen = true
			part = strings.TrimPrefix(part, "(")
		}
		scope := "field"
		if enclosingKind == "enum" {
			scope = "enum_value"
		}
		return part, hasParen, scope, true
	}

	trimmed := strings.TrimLeft(linePrefix, " \t")
	if !strings.HasPrefix(trimmed, "option ") && !strings.HasPrefix(trimmed, "option\t") {
		return "", false, "", false
	}
	rest := strings.TrimLeft(trimmed[len("option"):], " \t")
	if strings.ContainsRune(rest, '=') {
		return "", false, "", false
	}
	if strings.HasPrefix(rest, "(") {
		hasParen = true
		rest = strings.TrimPrefix(rest, "(")
	}
	scope := enclosingKind
	if scope == "rpc" {
		scope = "method"
	}
	return rest, hasParen, scope, true
}

func matchRPCTypeContext(linePrefix string) (prefix string, atStart bool, ok bool) {
	trimmed := strings.TrimLeft(linePrefix, " \t")
	if !strings.HasPrefix(trimmed, "rpc ") && !strings.HasPrefix(trimmed, "rpc\t") {
		return "", false, false
	}
	lp := strings.LastIndexByte(linePrefix, '(')
	if lp < 0 {
		return "", false, false
	}
	inside := linePrefix[lp+1:]
	if strings.ContainsRune(inside, ')') {
		return "", false, false
	}
	insideTrim := strings.TrimLeft(inside, " \t")
	if strings.HasPrefix(insideTrim, "stream ") || strings.HasPrefix(insideTrim, "stream\t") {
		return strings.TrimLeft(insideTrim[len("stream"):], " \t"), false, true
	}
	return insideTrim, true, true
}

func matchExtendContext(linePrefix string) (string, bool) {
	trimmed := strings.TrimLeft(linePrefix, " \t")
	if !strings.HasPrefix(trimmed, "extend ") && !strings.HasPrefix(trimmed, "extend\t") {
		return "", false
	}
	rest := strings.TrimLeft(trimmed[len("extend"):], " \t")
	if strings.ContainsAny(rest, "{ \t") {
		return "", false
	}
	return rest, true
}

func matchMapTypeContext(linePrefix string) (prefix string, isKey bool, ok bool) {
	idx := strings.LastIndex(linePrefix, "map<")
	if idx < 0 {
		return "", false, false
	}
	inside := linePrefix[idx+len("map<"):]
	if strings.ContainsRune(inside, '>') {
		return "", false, false
	}
	if comma := strings.IndexByte(inside, ','); comma >= 0 {
		return strings.TrimLeft(inside[comma+1:], " \t"), false, true
	}
	return strings.TrimLeft(inside, " \t"), true, true
}

func isFieldTypePosition(trimmed string) bool {
	if trimmed == "" {
		return true
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 1 {
		return !strings.HasSuffix(trimmed, " ") || fields[0] == "optional" || fields[0] == "repeated" || fields[0] == "required"
	}
	if len(fields) == 2 && (fields[0] == "optional" || fields[0] == "repeated" || fields[0] == "required") {
		return !strings.HasSuffix(trimmed, " ")
	}
	return false
}

func trailingQualifiedIdent(linePrefix string) string {
	end := len(linePrefix)
	start := end
	for start > 0 {
		b := linePrefix[start-1]
		if isIdentPart(b) || b == '.' {
			start--
		} else {
			break
		}
	}
	return linePrefix[start:end]
}
