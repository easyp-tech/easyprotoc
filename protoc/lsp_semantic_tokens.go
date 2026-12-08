package protoc

import (
	"slices"
	"strings"

	"github.com/easyp-tech/easyprotoc/internal/linker"
	"github.com/easyp-tech/easyprotoc/lexer"
	"github.com/easyp-tech/easyprotoc/parser"
)

const (
	semTokNamespace uint32 = iota
	semTokType
	semTokEnum
	semTokInterface
	semTokStruct
	semTokTypeParameter
	semTokVariable
	semTokProperty
	semTokEnumMember
	semTokFunction
	semTokMethod
	semTokKeyword
	semTokModifier
	semTokComment
	semTokString
	semTokNumber
	semTokOperator
)

const (
	semModDeclaration    uint32 = 1 << 0
	semModDefinition     uint32 = 1 << 1
	semModReadonly       uint32 = 1 << 2
	semModDeprecated     uint32 = 1 << 3
	semModDefaultLibrary uint32 = 1 << 4
)

var lspSemanticTokenTypes = []string{
	"namespace",
	"type",
	"enum",
	"interface",
	"struct",
	"typeParameter",
	"variable",
	"property",
	"enumMember",
	"function",
	"method",
	"keyword",
	"modifier",
	"comment",
	"string",
	"number",
	"operator",
}

var lspSemanticTokenModifiers = []string{
	"declaration",
	"definition",
	"readonly",
	"deprecated",
	"defaultLibrary",
}

// LSPSemanticTokenTypes returns the ordered token type legend for SemanticTokens.
func LSPSemanticTokenTypes() []string {
	return slices.Clone(lspSemanticTokenTypes)
}

// LSPSemanticTokenModifiers returns the ordered token modifier legend for SemanticTokens.
func LSPSemanticTokenModifiers() []string {
	return slices.Clone(lspSemanticTokenModifiers)
}

type semTokenOverride struct {
	tokType uint32
	mods    uint32
}

// SemanticTokens computes LSP delta-encoded semantic token tuples for canonicalPath.
func (s *LSPSession) SemanticTokens(canonicalPath string) []uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()

	fileID, ast, src, ok := s.lookupASTLocked(canonicalPath)
	if !ok || len(src) == 0 {
		return nil
	}

	li := s.getLineIndexLocked(ast.Path, src)
	ts := lexer.NewTokenStream(len(src)/12+8, len(li.starts)+2)
	_ = lexer.Lex(src, ts)

	overrides := s.buildSemanticOverridesLocked(fileID, ast, src)

	data := make([]uint32, 0, ts.Len()*5)
	prevLine := 0
	prevChar := 0

	emit := func(line, char, lengthUTF16 int, tokType, mods uint32) {
		if lengthUTF16 <= 0 {
			return
		}
		if line < prevLine || (line == prevLine && char < prevChar) {
			return
		}
		dLine := uint32(line - prevLine)
		dChar := uint32(char)
		if line == prevLine {
			dChar = uint32(char - prevChar)
		}
		data = append(data, dLine, dChar, uint32(lengthUTF16), tokType, mods)
		prevLine = line
		prevChar = char
	}

	emitSpan := func(start, end uint32, tokType, mods uint32) {
		if end <= start || int(end) > len(src) {
			return
		}
		// Split multi-line tokens (such as block comments) into one LSP token per line.
		segStart := start
		for i := start; i < end; i++ {
			if src[i] == '\n' {
				segEnd := i
				if segEnd > segStart && src[segEnd-1] == '\r' {
					segEnd--
				}
				if segEnd > segStart {
					pos := li.offsetToPosition(src, segStart)
					emit(pos.Line, pos.Character, utf16Len(src[segStart:segEnd]), tokType, mods)
				}
				segStart = i + 1
			}
		}
		if segStart < end {
			segEnd := end
			if segEnd > segStart && src[segEnd-1] == '\r' {
				segEnd--
			}
			if segEnd > segStart {
				pos := li.offsetToPosition(src, segStart)
				emit(pos.Line, pos.Character, utf16Len(src[segStart:segEnd]), tokType, mods)
			}
		}
	}

	n := ts.Len()
	for i := 0; i < n; i++ {
		k := ts.Kinds[i]
		start := ts.Starts[i]
		end := start + ts.Lens[i]
		if int(end) > len(src) {
			continue
		}

		if ov, exists := overrides[start]; exists {
			emitSpan(start, end, ov.tokType, ov.mods)
			continue
		}

		switch k {
		case lexer.KindLineComment, lexer.KindBlockComment:
			emitSpan(start, end, semTokComment, 0)
		case lexer.KindString:
			emitSpan(start, end, semTokString, 0)
		case lexer.KindInt, lexer.KindFloat:
			emitSpan(start, end, semTokNumber, 0)
		case lexer.KindIdent:
			word := string(src[start:end])
			if tokType, mods, classified := classifyProtoIdent(word); classified {
				emitSpan(start, end, tokType, mods)
			}
		}
	}

	return data
}

func (s *LSPSession) buildSemanticOverridesLocked(fileID uint32, ast *parser.ASTFile, src []byte) map[uint32]semTokenOverride {
	ov := make(map[uint32]semTokenOverride, len(ast.Messages)+len(ast.Fields)+len(ast.Enums)+len(ast.EnumValues)+len(ast.Methods)+16)

	markSpan := func(span parser.TextSpan, tokType, mods uint32) {
		if span.IsEmpty() || int(span.End) > len(src) {
			return
		}
		ov[span.Start] = semTokenOverride{tokType: tokType, mods: mods}
	}

	markDotted := func(span parser.TextSpan, terminalType, terminalMods uint32) {
		if span.IsEmpty() || int(span.End) > len(src) {
			return
		}
		segStart := span.Start
		lastSegStart := span.Start
		for i := span.Start; i < span.End; i++ {
			if src[i] == '.' {
				if i > segStart {
					ov[segStart] = semTokenOverride{tokType: semTokNamespace, mods: 0}
				}
				segStart = i + 1
				lastSegStart = segStart
			}
		}
		if lastSegStart < span.End {
			ov[lastSegStart] = semTokenOverride{tokType: terminalType, mods: terminalMods}
		}
	}

	markTypeRef := func(scope, resolved string, span parser.TextSpan) {
		if span.IsEmpty() || int(span.End) > len(src) {
			return
		}
		sym := s.resolveTypeOrCanonicalLocked(fileID, scope, resolved, span.String(ast.Src), false)
		tokType := semTokType
		var mods uint32
		if sym != nil {
			switch sym.Kind {
			case linker.SymMessage:
				tokType = semTokStruct
			case linker.SymEnum:
				tokType = semTokEnum
			case linker.SymExtension:
				tokType = semTokProperty
			}
			mods |= s.symbolSemanticModsLocked(sym)
		}
		markDotted(span, tokType, mods)
	}

	// Package segments -> namespace
	if !ast.Package.IsEmpty() && int(ast.Package.End) <= len(src) {
		markDotted(ast.Package, semTokNamespace, semModDeclaration)
	}

	// Import modifiers
	for _, imp := range ast.Imports {
		if !imp.ModifierSpan.IsEmpty() {
			markSpan(imp.ModifierSpan, semTokModifier, 0)
		}
	}

	pkg := ast.Package.String(ast.Src)
	markOptions := func(opts parser.Span32, scope string) {
		s.markOptionsSemanticLocked(fileID, ast, src, opts, scope, markSpan, markDotted)
	}
	markOptions(ast.FileOptions, pkg)

	// Messages, oneofs, fields
	for mi := range ast.Messages {
		m := &ast.Messages[mi]
		if m.IsMapEntry {
			for fi := m.Fields.Start; fi < m.Fields.End(); fi++ {
				fld := &ast.Fields[ast.ChildIndices[fi]]
				if fld.TypeKind == parser.TypeMessage || fld.TypeKind == parser.TypeEnum {
					markTypeRef(pkg, fld.TypeName.String(ast.Src), fld.TypeSpan)
				}
			}
			continue
		}
		mMods := semModDeclaration | semModDefinition
		if hasDeprecatedOption(ast, m.Options) {
			mMods |= semModDeprecated
		}
		markSpan(m.Name, semTokStruct, mMods)
		markOptions(m.Options, pkg)

		for oi := m.Oneofs.Start; oi < m.Oneofs.End(); oi++ {
			oo := &ast.Oneofs[ast.ChildIndices[oi]]
			if !oo.IsSynthetic {
				markSpan(oo.Name, semTokProperty, semModDeclaration)
				markOptions(oo.Options, pkg)
			}
		}

		for fi := m.Fields.Start; fi < m.Fields.End(); fi++ {
			fld := &ast.Fields[ast.ChildIndices[fi]]
			if !fld.LabelSpan.IsEmpty() {
				markSpan(fld.LabelSpan, semTokModifier, 0)
			}
			fMods := semModDeclaration
			if hasDeprecatedOption(ast, fld.Options) {
				fMods |= semModDeprecated
			}
			markSpan(fld.Name, semTokProperty, fMods)
			if fld.TypeKind == parser.TypeMessage || fld.TypeKind == parser.TypeEnum || fld.TypeKind == parser.TypeGroup {
				if !strings.HasPrefix(fld.TypeSpan.String(ast.Src), "map<") {
					markTypeRef(pkg, fld.TypeName.String(ast.Src), fld.TypeSpan)
				}
			}
			markOptions(fld.Options, pkg)
		}
	}

	// Enums & values
	for ei := range ast.Enums {
		en := &ast.Enums[ei]
		eMods := semModDeclaration | semModDefinition
		if hasDeprecatedOption(ast, en.Options) {
			eMods |= semModDeprecated
		}
		markSpan(en.Name, semTokEnum, eMods)
		markOptions(en.Options, pkg)
		for vi := en.Values.Start; vi < en.Values.End(); vi++ {
			ev := &ast.EnumValues[ast.ChildIndices[vi]]
			vMods := semModDeclaration | semModReadonly
			if hasDeprecatedOption(ast, ev.Options) {
				vMods |= semModDeprecated
			}
			markSpan(ev.Name, semTokEnumMember, vMods)
			markOptions(ev.Options, pkg)
		}
	}

	// Services & methods
	for si := range ast.Services {
		svc := &ast.Services[si]
		svcFull := joinFullName(pkg, svc.Name.String(ast.Src))
		sMods := semModDeclaration | semModDefinition
		if hasDeprecatedOption(ast, svc.Options) {
			sMods |= semModDeprecated
		}
		markSpan(svc.Name, semTokInterface, sMods)
		markOptions(svc.Options, svcFull)
		for mi := svc.Methods.Start; mi < svc.Methods.End(); mi++ {
			m := &ast.Methods[ast.ChildIndices[mi]]
			mMods := semModDeclaration
			if hasDeprecatedOption(ast, m.Options) {
				mMods |= semModDeprecated
			}
			markSpan(m.Name, semTokMethod, mMods)
			if !m.ClientStreamingSpan.IsEmpty() {
				markSpan(m.ClientStreamingSpan, semTokModifier, 0)
			}
			if !m.ServerStreamingSpan.IsEmpty() {
				markSpan(m.ServerStreamingSpan, semTokModifier, 0)
			}
			markTypeRef(svcFull, m.InputType.String(ast.Src), m.InputTypeSpan)
			markTypeRef(svcFull, m.OutputType.String(ast.Src), m.OutputTypeSpan)
			markOptions(m.Options, svcFull)
		}
	}

	// Extend blocks & extension fields
	for _, eb := range ast.Extends {
		markTypeRef(pkg, eb.Extendee.String(ast.Src), eb.ExtendeeSpan)
	}
	for ei := range ast.Extensions {
		ext := &ast.Extensions[ei]
		if !ext.LabelSpan.IsEmpty() {
			markSpan(ext.LabelSpan, semTokModifier, 0)
		}
		eMods := semModDeclaration
		if hasDeprecatedOption(ast, ext.Options) {
			eMods |= semModDeprecated
		}
		markSpan(ext.Name, semTokProperty, eMods)
		if ext.TypeKind == parser.TypeMessage || ext.TypeKind == parser.TypeEnum || ext.TypeKind == parser.TypeGroup {
			markTypeRef(pkg, ext.TypeName.String(ast.Src), ext.TypeSpan)
		}
		markOptions(ext.Options, pkg)
	}

	return ov
}

func (s *LSPSession) markOptionsSemanticLocked(
	fileID uint32,
	ast *parser.ASTFile,
	src []byte,
	opts parser.Span32,
	scope string,
	markSpan func(parser.TextSpan, uint32, uint32),
	markDotted func(parser.TextSpan, uint32, uint32),
) {
	if opts.IsEmpty() {
		return
	}
	for i := opts.Start; i < opts.End(); i++ {
		opt := &ast.Options[ast.ChildIndices[i]]
		for pi := opt.NameParts.Start; pi < opt.NameParts.End(); pi++ {
			part := ast.OptionNameParts[pi]
			if part.IsExtension {
				extName := strings.TrimSpace(part.Name.String(ast.Src))
				var mods uint32
				if sym, ok := s.symTable.ResolveSymbol(fileID, scope, extName); ok && sym != nil {
					mods |= s.symbolSemanticModsLocked(sym)
				}
				markDotted(part.Name, semTokProperty, mods)
			} else {
				markSpan(part.Name, semTokProperty, 0)
			}
		}
		if opt.ValKind == parser.OptionValAggregate && !opt.SubOptions.IsEmpty() {
			s.markOptionsSemanticLocked(fileID, ast, src, opt.SubOptions, scope, markSpan, markDotted)
		}
	}
}

func (s *LSPSession) symbolSemanticModsLocked(sym *linker.Symbol) uint32 {
	if sym == nil || s.symTable == nil || int(sym.FileID) >= len(s.symTable.Files) {
		return 0
	}
	tf := s.symTable.Files[sym.FileID]
	if tf == nil {
		return 0
	}
	var mods uint32
	if strings.HasPrefix(tf.Path, "google/protobuf/") {
		mods |= semModDefaultLibrary
	}
	switch sym.Kind {
	case linker.SymMessage:
		if int(sym.NodeIndex) < len(tf.Messages) && hasDeprecatedOption(tf, tf.Messages[sym.NodeIndex].Options) {
			mods |= semModDeprecated
		}
	case linker.SymEnum:
		if int(sym.NodeIndex) < len(tf.Enums) && hasDeprecatedOption(tf, tf.Enums[sym.NodeIndex].Options) {
			mods |= semModDeprecated
		}
	case linker.SymEnumValue:
		if int(sym.NodeIndex) < len(tf.EnumValues) && hasDeprecatedOption(tf, tf.EnumValues[sym.NodeIndex].Options) {
			mods |= semModDeprecated
		}
	case linker.SymField:
		if int(sym.NodeIndex) < len(tf.Fields) && hasDeprecatedOption(tf, tf.Fields[sym.NodeIndex].Options) {
			mods |= semModDeprecated
		}
	case linker.SymExtension:
		if int(sym.NodeIndex) < len(tf.Extensions) && hasDeprecatedOption(tf, tf.Extensions[sym.NodeIndex].Options) {
			mods |= semModDeprecated
		}
	case linker.SymService:
		if int(sym.NodeIndex) < len(tf.Services) && hasDeprecatedOption(tf, tf.Services[sym.NodeIndex].Options) {
			mods |= semModDeprecated
		}
	case linker.SymMethod:
		if int(sym.NodeIndex) < len(tf.Methods) && hasDeprecatedOption(tf, tf.Methods[sym.NodeIndex].Options) {
			mods |= semModDeprecated
		}
	}
	return mods
}

func hasDeprecatedOption(f *parser.ASTFile, opts parser.Span32) bool {
	if f == nil || opts.IsEmpty() {
		return false
	}
	for i := opts.Start; i < opts.End(); i++ {
		opt := &f.Options[f.ChildIndices[i]]
		if opt.NameParts.Count == 1 {
			part := f.OptionNameParts[opt.NameParts.Start]
			if !part.IsExtension && part.Name.String(f.Src) == "deprecated" && opt.ValSpan.String(f.Src) == "true" {
				return true
			}
		}
	}
	return false
}

func classifyProtoIdent(word string) (uint32, uint32, bool) {
	switch word {
	case "syntax", "edition", "package", "import", "option",
		"message", "enum", "service", "rpc", "returns",
		"oneof", "extend", "extensions", "reserved", "to", "max", "map", "group":
		return semTokKeyword, 0, true
	case "optional", "repeated", "required", "public", "weak", "stream", "export", "local":
		return semTokModifier, 0, true
	case "double", "float", "int32", "int64", "uint32", "uint64",
		"sint32", "sint64", "fixed32", "fixed64", "sfixed32", "sfixed64",
		"bool", "string", "bytes":
		return semTokType, semModDefaultLibrary, true
	case "true", "false":
		return semTokKeyword, 0, true
	default:
		return 0, 0, false
	}
}
