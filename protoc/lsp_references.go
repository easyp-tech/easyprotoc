package protoc

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/easyp-tech/easyprotoc/internal/linker"
	"github.com/easyp-tech/easyprotoc/parser"
)

// SymbolAt returns the resolved symbol's short name, fully-qualified name, and
// defining canonical path for the token at pos inside canonicalPath.
func (s *LSPSession) SymbolAt(canonicalPath string, pos LSPPosition) (name, fullName, definingPath string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	fileID, ast, src, found := s.lookupASTLocked(canonicalPath)
	if !found {
		return "", "", "", false
	}
	li := s.getLineIndexLocked(ast.Path, src)
	offset := li.positionToOffset(src, pos)

	hit, hitOK := s.findHitAtLocked(fileID, ast, offset)
	if !hitOK {
		return "", "", "", false
	}
	if hit.importRef != "" {
		return hit.importRef, hit.importRef, hit.importRef, true
	}
	if hit.sym == nil {
		return "", "", "", false
	}
	if int(hit.sym.FileID) < len(s.symTable.Files) && s.symTable.Files[hit.sym.FileID] != nil {
		definingPath = s.symTable.Files[hit.sym.FileID].Path
	}
	return hit.sym.Name, hit.sym.FullName, definingPath, true
}

// ReferencesAt returns all locations referencing the symbol or import at pos.
func (s *LSPSession) ReferencesAt(canonicalPath string, pos LSPPosition, includeDeclaration bool) ([]LSPLocation, bool) {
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
		locs := s.importReferencesLocked(hit.importRef)
		return locs, len(locs) > 0
	}
	if hit.sym == nil {
		return nil, false
	}

	refs := s.collectSymbolReferencesLocked(hit.sym, includeDeclaration)
	out := make([]LSPLocation, 0, len(refs))
	for _, r := range refs {
		out = append(out, LSPLocation{
			Path:  r.path,
			Range: r.fullRange,
		})
	}
	return out, len(out) > 0
}

// PrepareRenameAt checks whether the symbol at pos can be safely renamed and returns
// the identifier range under the cursor, the current identifier name, and the defining file path.
func (s *LSPSession) PrepareRenameAt(canonicalPath string, pos LSPPosition) (rng LSPRange, placeholder string, definingPath string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	fileID, ast, src, found := s.lookupASTLocked(canonicalPath)
	if !found {
		return LSPRange{}, "", "", false
	}
	li := s.getLineIndexLocked(ast.Path, src)
	offset := li.positionToOffset(src, pos)

	hit, hitOK := s.findHitAtLocked(fileID, ast, offset)
	if !hitOK || hit.sym == nil || hit.sym.Kind == linker.SymPackage {
		return LSPRange{}, "", "", false
	}
	if int(hit.sym.FileID) >= len(s.symTable.Files) || s.symTable.Files[hit.sym.FileID] == nil {
		return LSPRange{}, "", "", false
	}
	definingPath = s.symTable.Files[hit.sym.FileID].Path
	identSpan, spanOK := identifierSubSpan(src, hit.span, hit.sym.Name)
	if !spanOK {
		return LSPRange{}, "", "", false
	}
	return li.spanToRange(src, identSpan), hit.sym.Name, definingPath, true
}

// RenameAt computes qualifier-preserving workspace text edits renaming the symbol at pos to newName.
func (s *LSPSession) RenameAt(canonicalPath string, pos LSPPosition, newName string) (map[string][]LSPTextEdit, error) {
	if !isValidProtoIdentifier(newName) {
		return nil, fmt.Errorf("invalid protobuf identifier %q", newName)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	fileID, ast, src, found := s.lookupASTLocked(canonicalPath)
	if !found {
		return nil, fmt.Errorf("file %q not indexed", canonicalPath)
	}
	li := s.getLineIndexLocked(ast.Path, src)
	offset := li.positionToOffset(src, pos)

	hit, hitOK := s.findHitAtLocked(fileID, ast, offset)
	if !hitOK || hit.sym == nil || hit.sym.Kind == linker.SymPackage {
		return nil, errors.New("cannot rename symbol at position")
	}

	sym := hit.sym
	if newName != sym.Name {
		parentScope := ""
		if dot := strings.LastIndexByte(sym.FullName, '.'); dot >= 0 {
			parentScope = sym.FullName[:dot]
		}
		newFull := joinFullName(parentScope, newName)
		if existingID, exists := s.symTable.ByName[newFull]; exists && existingID != sym.ID {
			return nil, fmt.Errorf("symbol %q already exists", newFull)
		}
	}

	refs := s.collectSymbolReferencesLocked(sym, true)
	if len(refs) == 0 {
		return nil, errors.New("no references found for symbol")
	}

	editsByFile := make(map[string][]LSPTextEdit)
	for _, ref := range refs {
		editsByFile[ref.path] = append(editsByFile[ref.path], LSPTextEdit{
			Range:   ref.identRange,
			NewText: newName,
		})
	}
	for path, edits := range editsByFile {
		editsByFile[path] = dedupeAndSortEdits(edits)
	}
	return editsByFile, nil
}

type symbolRef struct {
	path       string
	fullRange  LSPRange
	identRange LSPRange
}

func (s *LSPSession) importReferencesLocked(targetImport string) []LSPLocation {
	var out []LSPLocation
	for _, f := range s.symTable.Files {
		if f == nil {
			continue
		}
		src := origSource(f)
		li := s.getLineIndexLocked(f.Path, src)
		for _, imp := range f.Imports {
			if imp.Path.String(f.Src) == targetImport {
				out = append(out, LSPLocation{
					Path:  f.Path,
					Range: li.spanToRange(src, imp.Path),
				})
			}
		}
	}
	sortLocations(out)
	return out
}

func (s *LSPSession) collectSymbolReferencesLocked(target *linker.Symbol, includeDecl bool) []symbolRef {
	if target == nil || s.symTable == nil {
		return nil
	}

	var refs []symbolRef
	seen := make(map[string]bool)
	addRef := func(f *parser.ASTFile, src []byte, li *lineIndex, fullSpan, identSpan parser.TextSpan) {
		if fullSpan.IsEmpty() || identSpan.IsEmpty() || int(identSpan.End) > len(src) {
			return
		}
		key := fmt.Sprintf("%s:%d:%d", f.Path, identSpan.Start, identSpan.End)
		if seen[key] {
			return
		}
		seen[key] = true
		refs = append(refs, symbolRef{
			path:       f.Path,
			fullRange:  li.spanToRange(src, fullSpan),
			identRange: li.spanToRange(src, identSpan),
		})
	}

	if includeDecl && int(target.FileID) < len(s.symTable.Files) && s.symTable.Files[target.FileID] != nil {
		df := s.symTable.Files[target.FileID]
		dsrc := origSource(df)
		dli := s.getLineIndexLocked(df.Path, dsrc)
		nameSpan, _ := symbolSpans(df, target)
		if !nameSpan.IsEmpty() {
			addRef(df, dsrc, dli, nameSpan, nameSpan)
		}
	}

	targetCanon := "." + target.FullName
	nestedPrefix := targetCanon + "."

	matchTypeRef := func(f *parser.ASTFile, src []byte, li *lineIndex, resolved string, writtenSpan parser.TextSpan) {
		if writtenSpan.IsEmpty() || int(writtenSpan.End) > len(src) {
			return
		}
		if resolved == targetCanon {
			if idSpan, ok := identifierSubSpan(src, writtenSpan, target.Name); ok {
				addRef(f, src, li, writtenSpan, idSpan)
			}
			return
		}
		if target.Kind == linker.SymMessage && strings.HasPrefix(resolved, nestedPrefix) {
			suffix := strings.TrimPrefix(resolved, nestedPrefix)
			if idSpan, ok := parentSegmentSubSpan(src, writtenSpan, target.Name, suffix); ok {
				addRef(f, src, li, idSpan, idSpan)
			}
		}
	}

	for fi, f := range s.symTable.Files {
		if f == nil {
			continue
		}
		fileID := uint32(fi)
		if !s.symTable.Vis.IsVisible(fileID, target.FileID) {
			continue
		}
		src := origSource(f)
		li := s.getLineIndexLocked(f.Path, src)
		pkg := f.Package.String(f.Src)

		// 1. Options (custom extensions)
		if target.Kind == linker.SymExtension {
			s.scanOptionsForExtLocked(fileID, f, src, li, f.FileOptions, pkg, target, addRef)
		}

		// 2. Messages & fields (including synthetic map entries whose field 2 holds value TypeSpan)
		for mi := range f.Messages {
			m := &f.Messages[mi]
			var scope string
			if target.Kind == linker.SymExtension && !m.IsMapEntry {
				scope = s.messageScopeLocked(f, uint32(mi), pkg)
				s.scanOptionsForExtLocked(fileID, f, src, li, m.Options, scope, target, addRef)
			}
			for fIdx := m.Fields.Start; fIdx < m.Fields.End(); fIdx++ {
				fld := &f.Fields[f.ChildIndices[fIdx]]
				if fld.TypeKind == parser.TypeMessage || fld.TypeKind == parser.TypeEnum || fld.TypeKind == parser.TypeGroup {
					matchTypeRef(f, src, li, fld.TypeName.String(f.Src), fld.TypeSpan)
				}
				if target.Kind == linker.SymExtension && !m.IsMapEntry {
					s.scanOptionsForExtLocked(fileID, f, src, li, fld.Options, scope, target, addRef)
				}
			}
		}

		// 3. Enums (custom options)
		if target.Kind == linker.SymExtension {
			for ei := range f.Enums {
				en := &f.Enums[ei]
				s.scanOptionsForExtLocked(fileID, f, src, li, en.Options, pkg, target, addRef)
				for vi := en.Values.Start; vi < en.Values.End(); vi++ {
					ev := &f.EnumValues[f.ChildIndices[vi]]
					s.scanOptionsForExtLocked(fileID, f, src, li, ev.Options, pkg, target, addRef)
				}
			}
		}

		// 4. Services & RPC methods
		for si := range f.Services {
			svc := &f.Services[si]
			svcFull := joinFullName(pkg, svc.Name.String(f.Src))
			if target.Kind == linker.SymExtension {
				s.scanOptionsForExtLocked(fileID, f, src, li, svc.Options, svcFull, target, addRef)
			}
			for mi := svc.Methods.Start; mi < svc.Methods.End(); mi++ {
				m := &f.Methods[f.ChildIndices[mi]]
				matchTypeRef(f, src, li, m.InputType.String(f.Src), m.InputTypeSpan)
				matchTypeRef(f, src, li, m.OutputType.String(f.Src), m.OutputTypeSpan)
				if target.Kind == linker.SymExtension {
					s.scanOptionsForExtLocked(fileID, f, src, li, m.Options, svcFull, target, addRef)
				}
			}
		}

		// 5. Extend blocks & extension fields
		for _, eb := range f.Extends {
			if sym := s.resolveTypeOrCanonicalLocked(fileID, pkg, eb.Extendee.String(f.Src), eb.ExtendeeSpan.String(f.Src), false); sym != nil {
				matchTypeRef(f, src, li, "."+sym.FullName, eb.ExtendeeSpan)
			}
		}
		for ei := range f.Extensions {
			ext := &f.Extensions[ei]
			if ext.TypeKind == parser.TypeMessage || ext.TypeKind == parser.TypeEnum || ext.TypeKind == parser.TypeGroup {
				matchTypeRef(f, src, li, ext.TypeName.String(f.Src), ext.TypeSpan)
			}
			if target.Kind == linker.SymExtension {
				s.scanOptionsForExtLocked(fileID, f, src, li, ext.Options, pkg, target, addRef)
			}
		}
	}

	sort.Slice(refs, func(i, j int) bool {
		if refs[i].path != refs[j].path {
			return refs[i].path < refs[j].path
		}
		if refs[i].identRange.Start.Line != refs[j].identRange.Start.Line {
			return refs[i].identRange.Start.Line < refs[j].identRange.Start.Line
		}
		return refs[i].identRange.Start.Character < refs[j].identRange.Start.Character
	})
	return refs
}

func (s *LSPSession) scanOptionsForExtLocked(
	fileID uint32,
	f *parser.ASTFile,
	src []byte,
	li *lineIndex,
	opts parser.Span32,
	scope string,
	target *linker.Symbol,
	addRef func(*parser.ASTFile, []byte, *lineIndex, parser.TextSpan, parser.TextSpan),
) {
	if opts.IsEmpty() {
		return
	}
	for i := opts.Start; i < opts.End(); i++ {
		opt := &f.Options[f.ChildIndices[i]]
		for pi := opt.NameParts.Start; pi < opt.NameParts.End(); pi++ {
			part := f.OptionNameParts[pi]
			if !part.IsExtension {
				continue
			}
			extName := strings.TrimSpace(part.Name.String(f.Src))
			if sym, ok := s.symTable.ResolveSymbol(fileID, scope, extName); ok && sym != nil && sym.ID == target.ID {
				if idSpan, ok := identifierSubSpan(src, part.Name, target.Name); ok {
					addRef(f, src, li, part.Name, idSpan)
				}
			}
		}
		if opt.ValKind == parser.OptionValAggregate && !opt.SubOptions.IsEmpty() {
			s.scanOptionsForExtLocked(fileID, f, src, li, opt.SubOptions, scope, target, addRef)
		}
	}
}

func (s *LSPSession) messageScopeLocked(f *parser.ASTFile, msgIdx uint32, pkg string) string {
	// Look up the symbol for msgIdx if indexed.
	if fileID, ok := s.symTable.FileIDs[f.Path]; ok && int(fileID) < len(s.symTable.FileSymbols) {
		for _, sid := range s.symTable.FileSymbols[fileID] {
			sym := &s.symTable.Symbols[sid]
			if sym.Kind == linker.SymMessage && sym.NodeIndex == msgIdx {
				return sym.FullName
			}
		}
	}
	return joinFullName(pkg, f.Messages[msgIdx].Name.String(f.Src))
}

func identifierSubSpan(src []byte, span parser.TextSpan, ident string) (parser.TextSpan, bool) {
	if span.IsEmpty() || ident == "" || int(span.End) > len(src) {
		return parser.TextSpan{}, false
	}
	start, end := span.Start, span.End
	for start < end && (src[start] == ' ' || src[start] == '\t') {
		start++
	}
	for end > start && (src[end-1] == ' ' || src[end-1] == '\t') {
		end--
	}
	text := string(src[start:end])
	if text == ident {
		return parser.TextSpan{Start: start, End: end}, true
	}
	suffix := "." + ident
	if strings.HasSuffix(text, suffix) {
		return parser.TextSpan{Start: end - uint32(len(ident)), End: end}, true
	}
	return parser.TextSpan{}, false
}

func parentSegmentSubSpan(src []byte, span parser.TextSpan, parentIdent, nestedSuffix string) (parser.TextSpan, bool) {
	if span.IsEmpty() || parentIdent == "" || nestedSuffix == "" || int(span.End) > len(src) {
		return parser.TextSpan{}, false
	}
	start, end := span.Start, span.End
	for start < end && (src[start] == ' ' || src[start] == '\t') {
		start++
	}
	for end > start && (src[end-1] == ' ' || src[end-1] == '\t') {
		end--
	}
	text := string(src[start:end])
	tail := parentIdent + "." + nestedSuffix
	if text == tail {
		return parser.TextSpan{Start: start, End: start + uint32(len(parentIdent))}, true
	}
	dottedTail := "." + tail
	if strings.HasSuffix(text, dottedTail) {
		segStart := end - uint32(len(tail))
		return parser.TextSpan{Start: segStart, End: segStart + uint32(len(parentIdent))}, true
	}
	return parser.TextSpan{}, false
}

func isValidProtoIdentifier(name string) bool {
	if name == "" || !isIdentStart(name[0]) {
		return false
	}
	for i := 1; i < len(name); i++ {
		if !isIdentPart(name[i]) {
			return false
		}
	}
	return true
}

func dedupeAndSortEdits(edits []LSPTextEdit) []LSPTextEdit {
	sort.Slice(edits, func(i, j int) bool {
		if edits[i].Range.Start.Line != edits[j].Range.Start.Line {
			return edits[i].Range.Start.Line < edits[j].Range.Start.Line
		}
		return edits[i].Range.Start.Character < edits[j].Range.Start.Character
	})
	out := edits[:0]
	for _, e := range edits {
		if len(out) > 0 && out[len(out)-1].Range == e.Range {
			continue
		}
		out = append(out, e)
	}
	return out
}

func sortLocations(locs []LSPLocation) {
	sort.Slice(locs, func(i, j int) bool {
		if locs[i].Path != locs[j].Path {
			return locs[i].Path < locs[j].Path
		}
		if locs[i].Range.Start.Line != locs[j].Range.Start.Line {
			return locs[i].Range.Start.Line < locs[j].Range.Start.Line
		}
		return locs[i].Range.Start.Character < locs[j].Range.Start.Character
	})
}
