package protoc

import (
	"fmt"
	"strings"

	"github.com/easyp-tech/easyprotoc/internal/linker"
	"github.com/easyp-tech/easyprotoc/internal/sourceinfo"
	"github.com/easyp-tech/easyprotoc/parser"
)

type queryHit struct {
	span      parser.TextSpan
	importRef string
	sym       *linker.Symbol
	// fallback for oneofs which are AST-only (not in linker.SymbolTable)
	oneofName string
	oneofFile string
	oneofSpan parser.TextSpan
}

// DefinitionAt returns the definition location(s) for the symbol or import at pos.
func (s *LSPSession) DefinitionAt(canonicalPath string, pos LSPPosition) ([]LSPLocation, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	fileID, ast, src, ok := s.lookupASTLocked(canonicalPath)
	if !ok {
		return nil, false
	}
	li := s.getLineIndexLocked(ast.Path, src)
	offset := li.positionToOffset(src, pos)

	hit, found := s.findHitAtLocked(fileID, ast, offset)
	if !found {
		return nil, false
	}
	if hit.importRef != "" {
		if _, exists := s.symTable.FileIDs[hit.importRef]; exists {
			return []LSPLocation{{Path: hit.importRef}}, true
		}
		return nil, false
	}
	if hit.oneofName != "" {
		targetSpan := hit.oneofSpan
		return []LSPLocation{{
			Path:  hit.oneofFile,
			Range: li.spanToRange(src, targetSpan),
		}}, true
	}
	if hit.sym == nil {
		return nil, false
	}
	loc, ok := s.symbolLocationLocked(hit.sym)
	if !ok {
		return nil, false
	}
	return []LSPLocation{loc}, true
}

// HoverAt returns Markdown hover documentation for the symbol or import at pos.
func (s *LSPSession) HoverAt(canonicalPath string, pos LSPPosition) (LSPHover, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	fileID, ast, src, ok := s.lookupASTLocked(canonicalPath)
	if !ok {
		return LSPHover{}, false
	}
	li := s.getLineIndexLocked(ast.Path, src)
	offset := li.positionToOffset(src, pos)

	hit, found := s.findHitAtLocked(fileID, ast, offset)
	if !found {
		return LSPHover{}, false
	}

	highlight := li.spanToRange(src, hit.span)
	if hit.importRef != "" {
		var b strings.Builder
		b.WriteString("```proto\nimport \"")
		b.WriteString(hit.importRef)
		b.WriteString("\";\n```")
		if targetID, exists := s.symTable.FileIDs[hit.importRef]; exists && int(targetID) < len(s.symTable.Files) && s.symTable.Files[targetID] != nil {
			tf := s.symTable.Files[targetID]
			if pkg := tf.Package.String(tf.Src); pkg != "" {
				fmt.Fprintf(&b, "\n\nPackage `%s`", pkg)
			}
		}
		return LSPHover{Markdown: b.String(), Range: highlight}, true
	}

	if hit.oneofName != "" {
		md := fmt.Sprintf("```proto\noneof %s\n```\n\n*Defined in `%s`*", hit.oneofName, hit.oneofFile)
		return LSPHover{Markdown: md, Range: highlight}, true
	}

	if hit.sym == nil {
		return LSPHover{}, false
	}
	md := s.formatSymbolHoverLocked(hit.sym)
	if md == "" {
		return LSPHover{}, false
	}
	return LSPHover{Markdown: md, Range: highlight}, true
}

// DocumentSymbols returns the hierarchical outline of declarations in canonicalPath.
func (s *LSPSession) DocumentSymbols(canonicalPath string) []LSPDocumentSymbol {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, ast, src, ok := s.lookupASTLocked(canonicalPath)
	if !ok {
		return nil
	}
	li := s.getLineIndexLocked(ast.Path, src)

	var symbols []LSPDocumentSymbol
	if pkg := ast.Package.String(ast.Src); pkg != "" && !ast.PackageSpan.IsEmpty() {
		symbols = append(symbols, LSPDocumentSymbol{
			Name:           pkg,
			Kind:           LSPSymbolPackage,
			Range:          li.spanToRange(src, ast.PackageSpan),
			SelectionRange: li.spanToRange(src, ast.Package),
		})
	}

	for _, decl := range ast.Decls {
		switch decl.Kind {
		case parser.DeclMessage:
			if int(decl.Index) < len(ast.Messages) && !ast.Messages[decl.Index].IsMapEntry {
				symbols = append(symbols, buildMessageSymbol(ast, src, li, decl.Index))
			}
		case parser.DeclEnum:
			if int(decl.Index) < len(ast.Enums) {
				symbols = append(symbols, buildEnumSymbol(ast, src, li, decl.Index))
			}
		case parser.DeclService:
			if int(decl.Index) < len(ast.Services) {
				symbols = append(symbols, buildServiceSymbol(ast, src, li, decl.Index))
			}
		case parser.DeclExtend:
			if int(decl.Index) < len(ast.Extends) {
				symbols = append(symbols, buildExtendSymbol(ast, src, li, decl.Index))
			}
		}
	}

	return symbols
}

func (s *LSPSession) lookupASTLocked(canonicalPath string) (uint32, *parser.ASTFile, []byte, bool) {
	if s.symTable == nil {
		return 0, nil, nil, false
	}
	clean := normalizeCanonical(canonicalPath)
	fileID, ok := s.symTable.FileIDs[clean]
	if !ok || int(fileID) >= len(s.symTable.Files) {
		return 0, nil, nil, false
	}
	ast := s.symTable.Files[fileID]
	if ast == nil {
		return 0, nil, nil, false
	}
	return fileID, ast, origSource(ast), true
}

func (s *LSPSession) findHitAtLocked(fileID uint32, ast *parser.ASTFile, offset uint32) (queryHit, bool) {
	// 1. Imports
	for _, imp := range ast.Imports {
		if containsOffset(imp.Span, offset) {
			return queryHit{
				span:      imp.Path,
				importRef: imp.Path.String(ast.Src),
			}, true
		}
	}

	pkg := ast.Package.String(ast.Src)

	// 2. File-level options
	if hit, ok := s.findOptionHitLocked(fileID, ast, ast.FileOptions, pkg, offset); ok {
		return hit, true
	}

	// 3. Top-level messages
	for i := ast.TopLevelMessages.Start; i < ast.TopLevelMessages.End(); i++ {
		msgIdx := ast.ChildIndices[i]
		if hit, ok := s.findMessageHitLocked(fileID, ast, msgIdx, pkg, offset); ok {
			return hit, true
		}
	}

	// 4. Top-level enums
	for i := ast.TopLevelEnums.Start; i < ast.TopLevelEnums.End(); i++ {
		enumIdx := ast.ChildIndices[i]
		if hit, ok := s.findEnumHitLocked(fileID, ast, enumIdx, pkg, offset); ok {
			return hit, true
		}
	}

	// 5. Services & RPC methods
	for si := range ast.Services {
		svc := &ast.Services[si]
		if !containsOffset(svc.Span, offset) {
			continue
		}
		svcFull := joinFullName(pkg, svc.Name.String(ast.Src))
		if containsOffset(svc.Name, offset) {
			if sym := s.symbolByNameLocked(svcFull); sym != nil {
				return queryHit{span: svc.Name, sym: sym}, true
			}
		}
		if hit, ok := s.findOptionHitLocked(fileID, ast, svc.Options, svcFull, offset); ok {
			return hit, true
		}
		for mi := svc.Methods.Start; mi < svc.Methods.End(); mi++ {
			methodIdx := ast.ChildIndices[mi]
			m := &ast.Methods[methodIdx]
			if !containsOffset(m.Span, offset) {
				continue
			}
			if containsOffset(m.Name, offset) {
				if sym := s.symbolByNameLocked(joinFullName(svcFull, m.Name.String(ast.Src))); sym != nil {
					return queryHit{span: m.Name, sym: sym}, true
				}
			}
			if containsOffset(m.InputTypeSpan, offset) {
				if sym := s.resolveTypeOrCanonicalLocked(fileID, svcFull, m.InputType.String(ast.Src), m.InputTypeSpan.String(ast.Src), false); sym != nil {
					return queryHit{span: m.InputTypeSpan, sym: sym}, true
				}
			}
			if containsOffset(m.OutputTypeSpan, offset) {
				if sym := s.resolveTypeOrCanonicalLocked(fileID, svcFull, m.OutputType.String(ast.Src), m.OutputTypeSpan.String(ast.Src), false); sym != nil {
					return queryHit{span: m.OutputTypeSpan, sym: sym}, true
				}
			}
			if hit, ok := s.findOptionHitLocked(fileID, ast, m.Options, svcFull, offset); ok {
				return hit, true
			}
		}
	}

	// 6. Top-level extend blocks & extension fields
	for _, extBlock := range ast.Extends {
		if !containsOffset(extBlock.Span, offset) {
			continue
		}
		if containsOffset(extBlock.ExtendeeSpan, offset) {
			if sym := s.resolveTypeOrCanonicalLocked(fileID, pkg, extBlock.Extendee.String(ast.Src), extBlock.ExtendeeSpan.String(ast.Src), false); sym != nil {
				return queryHit{span: extBlock.ExtendeeSpan, sym: sym}, true
			}
		}
		for fi := extBlock.FieldIndices.Start; fi < extBlock.FieldIndices.End(); fi++ {
			extIdx := ast.ChildIndices[fi]
			if int(extIdx) < len(ast.Extensions) {
				if hit, ok := s.findExtensionFieldHitLocked(fileID, ast, &ast.Extensions[extIdx], pkg, offset); ok {
					return hit, true
				}
			}
		}
	}

	return queryHit{}, false
}

func (s *LSPSession) findMessageHitLocked(fileID uint32, ast *parser.ASTFile, msgIdx uint32, parentScope string, offset uint32) (queryHit, bool) {
	m := &ast.Messages[msgIdx]
	if !m.IsMapEntry && !containsOffset(m.Span, offset) {
		return queryHit{}, false
	}

	mName := m.Name.String(ast.Src)
	mFull := joinFullName(parentScope, mName)

	// Synthetic map entries store the original source span of the value type in field 2.
	if m.IsMapEntry {
		for fi := m.Fields.Start; fi < m.Fields.End(); fi++ {
			fld := &ast.Fields[ast.ChildIndices[fi]]
			if containsOffset(fld.TypeSpan, offset) && (fld.TypeKind == parser.TypeMessage || fld.TypeKind == parser.TypeEnum || fld.TypeKind == parser.TypeUnresolved) {
				if sym := s.resolveTypeOrCanonicalLocked(fileID, parentScope, fld.TypeName.String(ast.Src), fld.TypeSpan.String(ast.Src), true); sym != nil {
					return queryHit{span: fld.TypeSpan, sym: sym}, true
				}
			}
		}
		return queryHit{}, false
	}

	if containsOffset(m.Name, offset) {
		if sym := s.symbolByNameLocked(mFull); sym != nil {
			return queryHit{span: m.Name, sym: sym}, true
		}
	}

	if hit, ok := s.findOptionHitLocked(fileID, ast, m.Options, mFull, offset); ok {
		return hit, true
	}

	// Check nested messages first (including synthetic map entries whose spans overlap map fields).
	for nmi := m.NestedMessages.Start; nmi < m.NestedMessages.End(); nmi++ {
		subIdx := ast.ChildIndices[nmi]
		if hit, ok := s.findMessageHitLocked(fileID, ast, subIdx, mFull, offset); ok {
			return hit, true
		}
	}

	for nei := m.NestedEnums.Start; nei < m.NestedEnums.End(); nei++ {
		enumIdx := ast.ChildIndices[nei]
		if hit, ok := s.findEnumHitLocked(fileID, ast, enumIdx, mFull, offset); ok {
			return hit, true
		}
	}

	for oi := m.Oneofs.Start; oi < m.Oneofs.End(); oi++ {
		oo := &ast.Oneofs[ast.ChildIndices[oi]]
		if oo.IsSynthetic {
			continue
		}
		if containsOffset(oo.Name, offset) {
			return queryHit{
				span:      oo.Name,
				oneofName: joinFullName(mFull, oo.Name.String(ast.Src)),
				oneofFile: ast.Path,
				oneofSpan: oo.Name,
			}, true
		}
		if hit, ok := s.findOptionHitLocked(fileID, ast, oo.Options, mFull, offset); ok {
			return hit, true
		}
	}

	for fi := m.Fields.Start; fi < m.Fields.End(); fi++ {
		fld := &ast.Fields[ast.ChildIndices[fi]]
		if !containsOffset(fld.Span, offset) {
			continue
		}
		if containsOffset(fld.Name, offset) {
			if sym := s.symbolByNameLocked(joinFullName(mFull, fld.Name.String(ast.Src))); sym != nil {
				return queryHit{span: fld.Name, sym: sym}, true
			}
		}
		if containsOffset(fld.TypeSpan, offset) && (fld.TypeKind == parser.TypeMessage || fld.TypeKind == parser.TypeEnum || fld.TypeKind == parser.TypeGroup || fld.TypeKind == parser.TypeUnresolved) {
			if sym := s.resolveTypeOrCanonicalLocked(fileID, mFull, fld.TypeName.String(ast.Src), fld.TypeSpan.String(ast.Src), true); sym != nil {
				return queryHit{span: fld.TypeSpan, sym: sym}, true
			}
		}
		if hit, ok := s.findOptionHitLocked(fileID, ast, fld.Options, mFull, offset); ok {
			return hit, true
		}
	}

	for _, decl := range m.Decls {
		if decl.Kind != parser.DeclExtend || int(decl.Index) >= len(ast.Extends) {
			continue
		}
		extBlock := &ast.Extends[decl.Index]
		if !containsOffset(extBlock.Span, offset) {
			continue
		}
		if containsOffset(extBlock.ExtendeeSpan, offset) {
			if sym := s.resolveTypeOrCanonicalLocked(fileID, mFull, extBlock.Extendee.String(ast.Src), extBlock.ExtendeeSpan.String(ast.Src), false); sym != nil {
				return queryHit{span: extBlock.ExtendeeSpan, sym: sym}, true
			}
		}
	}

	for exi := m.Extensions.Start; exi < m.Extensions.End(); exi++ {
		ext := &ast.Extensions[ast.ChildIndices[exi]]
		if hit, ok := s.findExtensionFieldHitLocked(fileID, ast, ext, mFull, offset); ok {
			return hit, true
		}
	}

	return queryHit{}, false
}

func (s *LSPSession) findEnumHitLocked(fileID uint32, ast *parser.ASTFile, enumIdx uint32, parentScope string, offset uint32) (queryHit, bool) {
	en := &ast.Enums[enumIdx]
	if !containsOffset(en.Span, offset) {
		return queryHit{}, false
	}
	enFull := joinFullName(parentScope, en.Name.String(ast.Src))
	if containsOffset(en.Name, offset) {
		if sym := s.symbolByNameLocked(enFull); sym != nil {
			return queryHit{span: en.Name, sym: sym}, true
		}
	}
	if hit, ok := s.findOptionHitLocked(fileID, ast, en.Options, enFull, offset); ok {
		return hit, true
	}
	for vi := en.Values.Start; vi < en.Values.End(); vi++ {
		ev := &ast.EnumValues[ast.ChildIndices[vi]]
		if !containsOffset(ev.Span, offset) {
			continue
		}
		if containsOffset(ev.Name, offset) {
			if sym := s.symbolByNameLocked(joinFullName(enFull, ev.Name.String(ast.Src))); sym != nil {
				return queryHit{span: ev.Name, sym: sym}, true
			}
		}
		if hit, ok := s.findOptionHitLocked(fileID, ast, ev.Options, enFull, offset); ok {
			return hit, true
		}
	}
	return queryHit{}, false
}

func (s *LSPSession) findExtensionFieldHitLocked(fileID uint32, ast *parser.ASTFile, ext *parser.FieldNode, scope string, offset uint32) (queryHit, bool) {
	if !containsOffset(ext.Span, offset) {
		return queryHit{}, false
	}
	if containsOffset(ext.Name, offset) {
		if sym := s.symbolByNameLocked(joinFullName(scope, ext.Name.String(ast.Src))); sym != nil {
			return queryHit{span: ext.Name, sym: sym}, true
		}
	}
	if containsOffset(ext.TypeSpan, offset) && (ext.TypeKind == parser.TypeMessage || ext.TypeKind == parser.TypeEnum || ext.TypeKind == parser.TypeGroup || ext.TypeKind == parser.TypeUnresolved) {
		if sym := s.resolveTypeOrCanonicalLocked(fileID, scope, ext.TypeName.String(ast.Src), ext.TypeSpan.String(ast.Src), true); sym != nil {
			return queryHit{span: ext.TypeSpan, sym: sym}, true
		}
	}
	if hit, ok := s.findOptionHitLocked(fileID, ast, ext.Options, scope, offset); ok {
		return hit, true
	}
	return queryHit{}, false
}

func (s *LSPSession) findOptionHitLocked(fileID uint32, ast *parser.ASTFile, opts parser.Span32, scope string, offset uint32) (queryHit, bool) {
	if opts.IsEmpty() {
		return queryHit{}, false
	}
	for i := opts.Start; i < opts.End(); i++ {
		opt := &ast.Options[ast.ChildIndices[i]]
		if !containsOffset(opt.Span, offset) {
			continue
		}
		for pi := opt.NameParts.Start; pi < opt.NameParts.End(); pi++ {
			part := ast.OptionNameParts[pi]
			if !part.IsExtension || !containsOffset(part.Name, offset) {
				continue
			}
			extName := strings.TrimSpace(part.Name.String(ast.Src))
			if sym, ok := s.symTable.ResolveSymbol(fileID, scope, extName); ok && sym != nil {
				return queryHit{span: part.Name, sym: sym}, true
			}
		}
		if opt.ValKind == parser.OptionValAggregate && !opt.SubOptions.IsEmpty() {
			if hit, ok := s.findOptionHitLocked(fileID, ast, opt.SubOptions, scope, offset); ok {
				return hit, true
			}
		}
	}
	return queryHit{}, false
}

func (s *LSPSession) resolveTypeOrCanonicalLocked(fileID uint32, scope, resolvedName, writtenName string, typesOnly bool) *linker.Symbol {
	if strings.HasPrefix(resolvedName, ".") {
		if sym := s.symbolByNameLocked(strings.TrimPrefix(resolvedName, ".")); sym != nil {
			return sym
		}
	}
	if writtenName != "" {
		if typesOnly {
			if sym, ok := s.symTable.ResolveType(fileID, scope, writtenName); ok {
				return sym
			}
		} else {
			if sym, ok := s.symTable.ResolveSymbol(fileID, scope, writtenName); ok {
				return sym
			}
		}
	}
	return nil
}

func (s *LSPSession) symbolByNameLocked(fullName string) *linker.Symbol {
	if s.symTable == nil {
		return nil
	}
	id, ok := s.symTable.ByName[fullName]
	if !ok || int(id) >= len(s.symTable.Symbols) {
		return nil
	}
	return &s.symTable.Symbols[id]
}

func (s *LSPSession) symbolLocationLocked(sym *linker.Symbol) (LSPLocation, bool) {
	if sym == nil || int(sym.FileID) >= len(s.symTable.Files) {
		return LSPLocation{}, false
	}
	tf := s.symTable.Files[sym.FileID]
	if tf == nil {
		return LSPLocation{}, false
	}
	tsrc := origSource(tf)
	tli := s.getLineIndexLocked(tf.Path, tsrc)
	nameSpan, _ := symbolSpans(tf, sym)
	return LSPLocation{
		Path:  tf.Path,
		Range: tli.spanToRange(tsrc, nameSpan),
	}, true
}

func (s *LSPSession) formatSymbolHoverLocked(sym *linker.Symbol) string {
	if sym == nil || int(sym.FileID) >= len(s.symTable.Files) {
		return ""
	}
	tf := s.symTable.Files[sym.FileID]
	if tf == nil {
		return ""
	}
	_, declSpan := symbolSpans(tf, sym)

	var sig strings.Builder
	sig.WriteString("```proto\n")
	switch sym.Kind {
	case linker.SymMessage:
		fmt.Fprintf(&sig, "message %s", sym.FullName)
	case linker.SymEnum:
		fmt.Fprintf(&sig, "enum %s", sym.FullName)
		if int(sym.NodeIndex) < len(tf.Enums) {
			en := &tf.Enums[sym.NodeIndex]
			limit := int(en.Values.Count)
			if limit > 8 {
				limit = 8
			}
			if limit > 0 {
				sig.WriteString(" {\n")
				for i := 0; i < limit; i++ {
					ev := &tf.EnumValues[tf.ChildIndices[en.Values.Start+uint32(i)]]
					fmt.Fprintf(&sig, "  %s = %d;\n", ev.Name.String(tf.Src), ev.Number)
				}
				if int(en.Values.Count) > limit {
					fmt.Fprintf(&sig, "  // ... (%d more)\n", int(en.Values.Count)-limit)
				}
				sig.WriteString("}")
			}
		}
	case linker.SymEnumValue:
		fmt.Fprintf(&sig, "%s = %d", sym.FullName, sym.TagNumber)
	case linker.SymField:
		if int(sym.NodeIndex) < len(tf.Fields) {
			fld := &tf.Fields[sym.NodeIndex]
			writeFieldSignature(&sig, tf, fld, sym.FullName)
		} else {
			fmt.Fprintf(&sig, "%s = %d", sym.FullName, sym.TagNumber)
		}
	case linker.SymExtension:
		extendee := strings.TrimPrefix(sym.Extendee, ".")
		typeName := displayTypeName(sym.TypeKind, sym.TypeName)
		fmt.Fprintf(&sig, "extend %s {\n  %s %s = %d;\n}", extendee, typeName, sym.FullName, sym.TagNumber)
	case linker.SymService:
		fmt.Fprintf(&sig, "service %s", sym.FullName)
	case linker.SymMethod:
		if int(sym.NodeIndex) < len(tf.Methods) {
			m := &tf.Methods[sym.NodeIndex]
			inType := strings.TrimPrefix(m.InputType.String(tf.Src), ".")
			outType := strings.TrimPrefix(m.OutputType.String(tf.Src), ".")
			inStream, outStream := "", ""
			if m.ClientStreaming {
				inStream = "stream "
			}
			if m.ServerStreaming {
				outStream = "stream "
			}
			fmt.Fprintf(&sig, "rpc %s(%s%s) returns (%s%s)", sym.FullName, inStream, inType, outStream, outType)
		} else {
			fmt.Fprintf(&sig, "rpc %s", sym.FullName)
		}
	default:
		return ""
	}
	sig.WriteString("\n```")

	if !declSpan.IsEmpty() {
		comments := s.getCommentsLocked(tf.Path, tf)
		doc := extractDocComment(comments, declSpan)
		if doc != "" {
			sig.WriteString("\n\n")
			sig.WriteString(doc)
		}
	}

	fmt.Fprintf(&sig, "\n\n*Defined in `%s`*", tf.Path)
	return sig.String()
}

func extractDocComment(comments *sourceinfo.CommentTable, declSpan parser.TextSpan) string {
	if comments == nil || declSpan.IsEmpty() {
		return ""
	}
	raw := comments.Leading(declSpan.Start)
	if raw == "" {
		raw = comments.Trailing(declSpan.End)
	}
	return formatDocComment(raw)
}

func formatDocComment(raw string) string {
	if raw == "" {
		return ""
	}
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	for i, line := range lines {
		line = strings.TrimPrefix(line, " ")
		lines[i] = strings.TrimRight(line, " \t")
	}
	start := 0
	for start < len(lines) && lines[start] == "" {
		start++
	}
	end := len(lines)
	for end > start && lines[end-1] == "" {
		end--
	}
	return strings.Join(lines[start:end], "\n")
}

func writeFieldSignature(b *strings.Builder, f *parser.ASTFile, fld *parser.FieldNode, fullName string) {
	if fld.Label == parser.LabelRepeated {
		b.WriteString("repeated ")
	} else if fld.Label == parser.LabelRequired {
		b.WriteString("required ")
	} else if fld.Proto3Optional || (f.Syntax == parser.SyntaxProto2 && fld.Label == parser.LabelOptional) {
		b.WriteString("optional ")
	}
	typeStr := displayTypeName(fld.TypeKind, fld.TypeName.String(f.Src))
	if !fld.TypeSpan.IsEmpty() && strings.HasPrefix(fld.TypeSpan.String(f.Src), "map<") {
		typeStr = fld.TypeSpan.String(f.Src)
	}
	fmt.Fprintf(b, "%s %s = %d", typeStr, fullName, fld.Number)
}

func displayTypeName(kind parser.FieldTypeKind, raw string) string {
	if raw != "" {
		return strings.TrimPrefix(raw, ".")
	}
	switch kind {
	case parser.TypeDouble:
		return "double"
	case parser.TypeFloat:
		return "float"
	case parser.TypeInt64:
		return "int64"
	case parser.TypeUint64:
		return "uint64"
	case parser.TypeInt32:
		return "int32"
	case parser.TypeFixed64:
		return "fixed64"
	case parser.TypeFixed32:
		return "fixed32"
	case parser.TypeBool:
		return "bool"
	case parser.TypeString:
		return "string"
	case parser.TypeBytes:
		return "bytes"
	case parser.TypeUint32:
		return "uint32"
	case parser.TypeSfixed32:
		return "sfixed32"
	case parser.TypeSfixed64:
		return "sfixed64"
	case parser.TypeSint32:
		return "sint32"
	case parser.TypeSint64:
		return "sint64"
	default:
		return "unknown"
	}
}

func symbolSpans(f *parser.ASTFile, sym *linker.Symbol) (nameSpan parser.TextSpan, declSpan parser.TextSpan) {
	switch sym.Kind {
	case linker.SymMessage:
		if int(sym.NodeIndex) < len(f.Messages) {
			m := &f.Messages[sym.NodeIndex]
			return m.Name, m.Span
		}
	case linker.SymEnum:
		if int(sym.NodeIndex) < len(f.Enums) {
			e := &f.Enums[sym.NodeIndex]
			return e.Name, e.Span
		}
	case linker.SymEnumValue:
		if int(sym.NodeIndex) < len(f.EnumValues) {
			ev := &f.EnumValues[sym.NodeIndex]
			return ev.Name, ev.Span
		}
	case linker.SymField:
		if int(sym.NodeIndex) < len(f.Fields) {
			fld := &f.Fields[sym.NodeIndex]
			return fld.Name, fld.Span
		}
	case linker.SymExtension:
		if int(sym.NodeIndex) < len(f.Extensions) {
			ext := &f.Extensions[sym.NodeIndex]
			return ext.Name, ext.Span
		}
	case linker.SymService:
		if int(sym.NodeIndex) < len(f.Services) {
			svc := &f.Services[sym.NodeIndex]
			return svc.Name, svc.Span
		}
	case linker.SymMethod:
		if int(sym.NodeIndex) < len(f.Methods) {
			m := &f.Methods[sym.NodeIndex]
			return m.Name, m.Span
		}
	}
	return parser.TextSpan{}, parser.TextSpan{}
}

func buildMessageSymbol(ast *parser.ASTFile, src []byte, li *lineIndex, msgIdx uint32) LSPDocumentSymbol {
	m := &ast.Messages[msgIdx]
	sym := LSPDocumentSymbol{
		Name:           m.Name.String(ast.Src),
		Kind:           LSPSymbolStruct,
		Range:          li.spanToRange(src, m.Span),
		SelectionRange: li.spanToRange(src, m.Name),
	}

	oneofChildren := make(map[int32][]LSPDocumentSymbol)
	for fi := m.Fields.Start; fi < m.Fields.End(); fi++ {
		fld := &ast.Fields[ast.ChildIndices[fi]]
		if fld.OneofIndex >= 0 && int(fld.OneofIndex) < int(m.Oneofs.Count) {
			ooIdx := ast.ChildIndices[m.Oneofs.Start+uint32(fld.OneofIndex)]
			if !ast.Oneofs[ooIdx].IsSynthetic {
				oneofChildren[fld.OneofIndex] = append(oneofChildren[fld.OneofIndex], buildFieldSymbol(ast, src, li, fld))
			}
		}
	}

	for _, decl := range m.Decls {
		switch decl.Kind {
		case parser.DeclField:
			if int(decl.Index) < len(ast.Fields) {
				fld := &ast.Fields[decl.Index]
				if fld.OneofIndex >= 0 && int(fld.OneofIndex) < int(m.Oneofs.Count) {
					ooIdx := ast.ChildIndices[m.Oneofs.Start+uint32(fld.OneofIndex)]
					if !ast.Oneofs[ooIdx].IsSynthetic {
						continue
					}
				}
				sym.Children = append(sym.Children, buildFieldSymbol(ast, src, li, fld))
			}
		case parser.DeclOneof:
			if int(decl.Index) < len(ast.Oneofs) && !ast.Oneofs[decl.Index].IsSynthetic {
				oo := &ast.Oneofs[decl.Index]
				var localIdx int32 = -1
				for k := uint32(0); k < m.Oneofs.Count; k++ {
					if ast.ChildIndices[m.Oneofs.Start+k] == decl.Index {
						localIdx = int32(k)
						break
					}
				}
				sym.Children = append(sym.Children, LSPDocumentSymbol{
					Name:           oo.Name.String(ast.Src),
					Detail:         "oneof",
					Kind:           LSPSymbolProperty,
					Range:          li.spanToRange(src, oo.Span),
					SelectionRange: li.spanToRange(src, oo.Name),
					Children:       oneofChildren[localIdx],
				})
			}
		case parser.DeclMessage:
			if int(decl.Index) < len(ast.Messages) && !ast.Messages[decl.Index].IsMapEntry {
				sym.Children = append(sym.Children, buildMessageSymbol(ast, src, li, decl.Index))
			}
		case parser.DeclEnum:
			if int(decl.Index) < len(ast.Enums) {
				sym.Children = append(sym.Children, buildEnumSymbol(ast, src, li, decl.Index))
			}
		case parser.DeclExtend:
			if int(decl.Index) < len(ast.Extends) {
				sym.Children = append(sym.Children, buildExtendSymbol(ast, src, li, decl.Index))
			}
		}
	}
	return sym
}

func buildFieldSymbol(ast *parser.ASTFile, src []byte, li *lineIndex, fld *parser.FieldNode) LSPDocumentSymbol {
	typeStr := displayTypeName(fld.TypeKind, fld.TypeName.String(ast.Src))
	if !fld.TypeSpan.IsEmpty() && strings.HasPrefix(fld.TypeSpan.String(ast.Src), "map<") {
		typeStr = fld.TypeSpan.String(ast.Src)
	}
	return LSPDocumentSymbol{
		Name:           fld.Name.String(ast.Src),
		Detail:         fmt.Sprintf("%s = %d", typeStr, fld.Number),
		Kind:           LSPSymbolField,
		Range:          li.spanToRange(src, fld.Span),
		SelectionRange: li.spanToRange(src, fld.Name),
	}
}

func buildEnumSymbol(ast *parser.ASTFile, src []byte, li *lineIndex, enumIdx uint32) LSPDocumentSymbol {
	en := &ast.Enums[enumIdx]
	sym := LSPDocumentSymbol{
		Name:           en.Name.String(ast.Src),
		Kind:           LSPSymbolEnum,
		Range:          li.spanToRange(src, en.Span),
		SelectionRange: li.spanToRange(src, en.Name),
	}
	for vi := en.Values.Start; vi < en.Values.End(); vi++ {
		ev := &ast.EnumValues[ast.ChildIndices[vi]]
		sym.Children = append(sym.Children, LSPDocumentSymbol{
			Name:           ev.Name.String(ast.Src),
			Detail:         fmt.Sprintf("= %d", ev.Number),
			Kind:           LSPSymbolEnumMember,
			Range:          li.spanToRange(src, ev.Span),
			SelectionRange: li.spanToRange(src, ev.Name),
		})
	}
	return sym
}

func buildServiceSymbol(ast *parser.ASTFile, src []byte, li *lineIndex, svcIdx uint32) LSPDocumentSymbol {
	svc := &ast.Services[svcIdx]
	sym := LSPDocumentSymbol{
		Name:           svc.Name.String(ast.Src),
		Kind:           LSPSymbolInterface,
		Range:          li.spanToRange(src, svc.Span),
		SelectionRange: li.spanToRange(src, svc.Name),
	}
	for mi := svc.Methods.Start; mi < svc.Methods.End(); mi++ {
		m := &ast.Methods[ast.ChildIndices[mi]]
		inType := strings.TrimPrefix(m.InputType.String(ast.Src), ".")
		outType := strings.TrimPrefix(m.OutputType.String(ast.Src), ".")
		sym.Children = append(sym.Children, LSPDocumentSymbol{
			Name:           m.Name.String(ast.Src),
			Detail:         fmt.Sprintf("(%s) returns (%s)", inType, outType),
			Kind:           LSPSymbolMethod,
			Range:          li.spanToRange(src, m.Span),
			SelectionRange: li.spanToRange(src, m.Name),
		})
	}
	return sym
}

func buildExtendSymbol(ast *parser.ASTFile, src []byte, li *lineIndex, extIdx uint32) LSPDocumentSymbol {
	eb := &ast.Extends[extIdx]
	extendee := strings.TrimPrefix(eb.Extendee.String(ast.Src), ".")
	sym := LSPDocumentSymbol{
		Name:           "extend " + extendee,
		Kind:           LSPSymbolClass,
		Range:          li.spanToRange(src, eb.Span),
		SelectionRange: li.spanToRange(src, eb.ExtendeeSpan),
	}
	for fi := eb.FieldIndices.Start; fi < eb.FieldIndices.End(); fi++ {
		idx := ast.ChildIndices[fi]
		if int(idx) < len(ast.Extensions) {
			sym.Children = append(sym.Children, buildFieldSymbol(ast, src, li, &ast.Extensions[idx]))
		}
	}
	return sym
}

func containsOffset(span parser.TextSpan, offset uint32) bool {
	if span.IsEmpty() {
		return false
	}
	return offset >= span.Start && offset <= span.End
}

func joinFullName(scope, name string) string {
	if scope == "" {
		return name
	}
	if name == "" {
		return scope
	}
	return scope + "." + name
}
