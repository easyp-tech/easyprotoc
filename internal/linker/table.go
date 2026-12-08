package linker

import (
	"fmt"
	"math"
	"strings"

	"github.com/easyp-tech/easyprotoc/parser"
)

// ExtKey uniquely identifies an extension by its target extendee and tag number.
type ExtKey struct {
	Extendee string // Canonical name with leading dot, e.g. ".google.protobuf.FieldOptions"
	Tag      int32  // Field tag number, e.g. 1052
}

// SymbolTable maintains the global symbol registry and indexes across all compilation units.
type SymbolTable struct {
	Symbols     []Symbol
	ByName      map[string]uint32 // FullName (without leading dot) -> SymbolID
	Extensions  map[ExtKey]uint32 // (Extendee, Tag) -> SymbolID
	FileIDs     map[string]uint32 // CanonicalPath -> FileID
	Files       []*parser.ASTFile
	FileSymbols [][]uint32 // FileID -> slice of SymbolIDs defined in that file
	Vis         *Visibility

	// MessageFields: Canonical message name (with leading dot) -> field name -> FieldInfo
	MessageFields map[string]map[string]FieldInfo

	// EnumValues: Canonical enum name (with leading dot) -> value name -> int32
	EnumValues map[string]map[string]int32

	// uses records, per file, the files defining symbols it resolved while
	// tracking is on. Tracking is not safe for concurrent resolution.
	uses     []map[uint32]struct{}
	tracking bool

	// freeIDs stores reusable indices in Symbols freed by ReindexFile.
	freeIDs []uint32
}

// TrackUses starts recording which files each file's resolved names come from.
// Call it before ResolveTypes and stop it before resolving concurrently.
func (t *SymbolTable) TrackUses() {
	if t.uses == nil {
		t.uses = make([]map[uint32]struct{}, len(t.Files))
		for i := range t.uses {
			t.uses[i] = make(map[uint32]struct{})
		}
	}
	t.tracking = true
}

// StopTrackingUses keeps the recorded uses and stops recording.
func (t *SymbolTable) StopTrackingUses() { t.tracking = false }

// UsedFiles returns the IDs of files that define symbols fileID resolved while
// tracking was on, excluding packages. The order is unspecified.
func (t *SymbolTable) UsedFiles(fileID uint32) []uint32 {
	if int(fileID) >= len(t.uses) {
		return nil
	}
	ids := make([]uint32, 0, len(t.uses[fileID]))
	for id := range t.uses[fileID] {
		ids = append(ids, id)
	}
	return ids
}

// NewSymbolTable constructs and indexes a SymbolTable from topologically sorted AST files.
func NewSymbolTable(files []*parser.ASTFile, fileMap map[string]*parser.ASTFile) *SymbolTable {
	numFiles := len(files)
	table := &SymbolTable{
		Symbols:       make([]Symbol, 0, 1024),
		ByName:        make(map[string]uint32, 1024),
		Extensions:    make(map[ExtKey]uint32, 256),
		FileIDs:       make(map[string]uint32, numFiles),
		Files:         files,
		FileSymbols:   make([][]uint32, numFiles),
		Vis:           NewVisibility(numFiles),
		MessageFields: make(map[string]map[string]FieldInfo, 512),
		EnumValues:    make(map[string]map[string]int32, 256),
	}

	// 1. Assign FileIDs
	for i, f := range files {
		table.FileIDs[f.Path] = uint32(i)
	}

	// 2. Build visibility bitset and propagate public imports
	table.RebuildVisibility()

	// 3. Index symbols across all files
	for i, f := range files {
		fileID := uint32(i)
		table.indexFileSymbols(fileID, f)
	}

	return table
}

// RebuildVisibility constructs the file visibility bitset matrix from the
// current Files slice, including transitive public imports.
func (t *SymbolTable) RebuildVisibility() {
	numFiles := len(t.Files)
	t.Vis = NewVisibility(numFiles)
	if numFiles == 0 {
		return
	}

	publicBits := make([][]uint64, numFiles)
	for i := range publicBits {
		publicBits[i] = make([]uint64, t.Vis.NumWords())
	}

	for i, f := range t.Files {
		callerID := uint32(i)
		t.Vis.SetVisible(callerID, callerID)
		if f == nil {
			continue
		}
		for _, imp := range f.Imports {
			impPath := imp.Path.String(f.Src)
			if targetID, ok := t.FileIDs[impPath]; ok {
				t.Vis.SetVisible(callerID, targetID)
				if imp.Kind == parser.ImportPublic {
					publicBits[callerID][int(targetID)/64] |= uint64(1) << (targetID % 64)
				}
			}
		}
	}

	// Fixed-point propagation handles public imports regardless of Files order.
	for changed := true; changed; {
		changed = false
		for i, f := range t.Files {
			if f == nil {
				continue
			}
			callerID := uint32(i)
			for _, imp := range f.Imports {
				impPath := imp.Path.String(f.Src)
				targetID, ok := t.FileIDs[impPath]
				if !ok {
					continue
				}
				if imp.Kind == parser.ImportPublic {
					for w := 0; w < t.Vis.NumWords(); w++ {
						before := publicBits[callerID][w]
						after := before | publicBits[targetID][w]
						if after != before {
							publicBits[callerID][w] = after
							changed = true
						}
					}
				}
			}
		}
	}

	for i, f := range t.Files {
		if f == nil {
			continue
		}
		callerID := uint32(i)
		for _, imp := range f.Imports {
			impPath := imp.Path.String(f.Src)
			if targetID, ok := t.FileIDs[impPath]; ok {
				t.Vis.MergeBits(callerID, publicBits[targetID])
			}
		}
	}
}

// AddFile registers a new file in the SymbolTable, updates visibility, and indexes its symbols.
func (t *SymbolTable) AddFile(f *parser.ASTFile) uint32 {
	if existingID, ok := t.FileIDs[f.Path]; ok {
		t.ReindexFile(existingID, f)
		t.RebuildVisibility()
		return existingID
	}
	fileID := uint32(len(t.Files))
	t.FileIDs[f.Path] = fileID
	t.Files = append(t.Files, f)
	t.FileSymbols = append(t.FileSymbols, nil)
	if t.uses != nil {
		t.uses = append(t.uses, make(map[uint32]struct{}))
	}
	t.RebuildVisibility()
	t.indexFileSymbols(fileID, f)
	return fileID
}

// AddFiles registers multiple files in the SymbolTable, rebuilds visibility once,
// and indexes symbols for every newly added or replaced file.
func (t *SymbolTable) AddFiles(files []*parser.ASTFile) []uint32 {
	if len(files) == 0 {
		return nil
	}
	ids := make([]uint32, 0, len(files))
	for _, f := range files {
		if f == nil {
			continue
		}
		if existingID, ok := t.FileIDs[f.Path]; ok {
			t.ClearFileSymbols(existingID)
			t.Files[existingID] = f
			ids = append(ids, existingID)
			continue
		}
		fileID := uint32(len(t.Files))
		t.FileIDs[f.Path] = fileID
		t.Files = append(t.Files, f)
		t.FileSymbols = append(t.FileSymbols, nil)
		if t.uses != nil {
			t.uses = append(t.uses, make(map[uint32]struct{}))
		}
		ids = append(ids, fileID)
	}
	t.RebuildVisibility()
	for _, id := range ids {
		if int(id) < len(t.Files) && t.Files[id] != nil {
			t.indexFileSymbols(id, t.Files[id])
		}
	}
	return ids
}

// DirectImporters returns IDs of files that directly import canonicalPath.
func (t *SymbolTable) DirectImporters(canonicalPath string) []uint32 {
	var out []uint32
	for i, f := range t.Files {
		if f == nil || f.Path == canonicalPath {
			continue
		}
		for _, imp := range f.Imports {
			if imp.Path.String(f.Src) == canonicalPath {
				out = append(out, uint32(i))
				break
			}
		}
	}
	return out
}

// ClearFileSymbols removes all symbol table entries belonging to fileID.
func (t *SymbolTable) ClearFileSymbols(fileID uint32) {
	if int(fileID) >= len(t.FileSymbols) {
		return
	}
	for _, id := range t.FileSymbols[fileID] {
		if int(id) >= len(t.Symbols) {
			continue
		}
		sym := t.Symbols[id]
		if sym.Kind != SymPackage {
			if curID, ok := t.ByName[sym.FullName]; ok && curID == id {
				delete(t.ByName, sym.FullName)
			}
			switch sym.Kind {
			case SymMessage:
				delete(t.MessageFields, "."+sym.FullName)
			case SymEnum:
				delete(t.EnumValues, "."+sym.FullName)
			case SymExtension:
				key := ExtKey{Extendee: sym.Extendee, Tag: sym.TagNumber}
				if curID, ok := t.Extensions[key]; ok && curID == id {
					delete(t.Extensions, key)
				}
			}
		}
		t.Symbols[id] = Symbol{}
		t.freeIDs = append(t.freeIDs, id)
	}
	t.FileSymbols[fileID] = t.FileSymbols[fileID][:0]
}

// ReindexFile replaces a single file's AST in the SymbolTable and re-indexes its symbols.
func (t *SymbolTable) ReindexFile(fileID uint32, f *parser.ASTFile) {
	if int(fileID) < len(t.Files) {
		t.ClearFileSymbols(fileID)
		t.Files[fileID] = f
	}
	if f != nil {
		t.indexFileSymbols(fileID, f)
	}
}

func (t *SymbolTable) addSymbol(kind SymbolKind, fileID uint32, parentID uint32, name string, fullName string, nodeIdx uint32) uint32 {
	var symID uint32
	if n := len(t.freeIDs); n > 0 {
		symID = t.freeIDs[n-1]
		t.freeIDs = t.freeIDs[:n-1]
		t.Symbols[symID] = Symbol{
			ID:        symID,
			Kind:      kind,
			FileID:    fileID,
			ParentID:  parentID,
			Name:      name,
			FullName:  fullName,
			NodeIndex: nodeIdx,
		}
	} else {
		symID = uint32(len(t.Symbols))
		t.Symbols = append(t.Symbols, Symbol{
			ID:        symID,
			Kind:      kind,
			FileID:    fileID,
			ParentID:  parentID,
			Name:      name,
			FullName:  fullName,
			NodeIndex: nodeIdx,
		})
	}
	if int(fileID) < len(t.FileSymbols) && kind != SymPackage {
		t.FileSymbols[fileID] = append(t.FileSymbols[fileID], symID)
	}
	// Do not overwrite earlier symbols of same name (first wins in same scope)
	if existingID, exists := t.ByName[fullName]; !exists {
		t.ByName[fullName] = symID
	} else if kind != SymPackage && t.Symbols[existingID].Kind != SymPackage {
		f := t.Files[fileID]
		offset := uint32(0)
		switch kind {
		case SymMessage:
			if int(nodeIdx) < len(f.Messages) {
				offset = f.Messages[nodeIdx].Name.Start
			}
		case SymEnum:
			if int(nodeIdx) < len(f.Enums) {
				offset = f.Enums[nodeIdx].Name.Start
			}
		case SymService:
			if int(nodeIdx) < len(f.Services) {
				offset = f.Services[nodeIdx].Name.Start
			}
		}
		var line, col int
		if offset > 0 {
			line, col = f.LineCol(offset)
		}
		dispPath := f.DisplayPath
		if dispPath == "" {
			dispPath = f.Path
		}
		f.Errors = append(f.Errors, parser.Diagnostic{
			Path:    dispPath,
			Line:    line,
			Col:     col,
			Message: fmt.Sprintf("%q is already defined.", name),
		})
	}
	return symID
}

func joinScope(parent, name string) string {
	if parent == "" {
		return name
	}
	if name == "" {
		return parent
	}
	return parent + "." + name
}

func (t *SymbolTable) indexFileSymbols(fileID uint32, f *parser.ASTFile) {
	pkg := f.Package.String(f.Src)
	if pkg != "" {
		// Index package and prefixes
		parts := strings.Split(pkg, ".")
		cur := ""
		for _, part := range parts {
			cur = joinScope(cur, part)
			if _, ok := t.ByName[cur]; !ok {
				t.addSymbol(SymPackage, fileID, NoParent, part, cur, 0)
			}
		}
	}

	// Top-level Enums
	for i := f.TopLevelEnums.Start; i < f.TopLevelEnums.End(); i++ {
		enumIdx := f.ChildIndices[i]
		t.indexEnum(fileID, f, enumIdx, pkg, NoParent)
	}

	// Top-level Messages
	for i := f.TopLevelMessages.Start; i < f.TopLevelMessages.End(); i++ {
		msgIdx := f.ChildIndices[i]
		t.indexMessage(fileID, f, msgIdx, pkg, NoParent)
	}

	// Top-level Extensions
	for _, ei := range children(f, f.TopLevelExtensions) {
		ext := &f.Extensions[ei]
		extName := ext.Name.String(f.Src)
		extFullName := joinScope(pkg, extName)
		symID := t.addSymbol(SymExtension, fileID, NoParent, extName, extFullName, ei)
		t.Symbols[symID].TagNumber = ext.Number
		t.Symbols[symID].TypeKind = ext.TypeKind
		t.Symbols[symID].TypeName = ext.TypeName.String(f.Src)
		t.Symbols[symID].Label = ext.Label
		t.Symbols[symID].Extendee = ext.Extendee.String(f.Src)
	}

	// Services & Methods
	for si := range f.Services {
		svc := &f.Services[si]
		svcName := svc.Name.String(f.Src)
		svcFullName := joinScope(pkg, svcName)
		svcSymID := t.addSymbol(SymService, fileID, NoParent, svcName, svcFullName, uint32(si))

		for mi := svc.Methods.Start; mi < svc.Methods.End(); mi++ {
			methodIdx := f.ChildIndices[mi]
			method := &f.Methods[methodIdx]
			mName := method.Name.String(f.Src)
			mFullName := joinScope(svcFullName, mName)
			t.addSymbol(SymMethod, fileID, svcSymID, mName, mFullName, methodIdx)
		}
	}
}

func (t *SymbolTable) indexEnum(fileID uint32, f *parser.ASTFile, enumIdx uint32, parentScope string, parentSymID uint32) {
	en := &f.Enums[enumIdx]
	enName := en.Name.String(f.Src)
	enFullName := joinScope(parentScope, enName)
	canonicalEnum := "." + enFullName
	symID := t.addSymbol(SymEnum, fileID, parentSymID, enName, enFullName, enumIdx)

	if _, ok := t.EnumValues[canonicalEnum]; !ok {
		t.EnumValues[canonicalEnum] = make(map[string]int32, en.Values.Count)
	}

	for vi := en.Values.Start; vi < en.Values.End(); vi++ {
		valIdx := f.ChildIndices[vi]
		ev := &f.EnumValues[valIdx]
		evName := ev.Name.String(f.Src)
		t.EnumValues[canonicalEnum][evName] = ev.Number

		// In protobuf C++ scoping, enum values are in the parent scope of the enum
		valFullName := joinScope(parentScope, evName)
		valSymID := t.addSymbol(SymEnumValue, fileID, symID, evName, valFullName, valIdx)
		t.Symbols[valSymID].TagNumber = ev.Number

		// Also register under enum name (e.g. MyEnum.VAL)
		scopedName := joinScope(enFullName, evName)
		if scopedName != valFullName {
			scopedSymID := t.addSymbol(SymEnumValue, fileID, symID, evName, scopedName, valIdx)
			t.Symbols[scopedSymID].TagNumber = ev.Number
		}
	}
}

func isMessageSetOption(f *parser.ASTFile, m *parser.MessageNode) bool {
	for _, oi := range children(f, m.Options) {
		opt := &f.Options[oi]
		parts := f.OptionNameParts[opt.NameParts.Start:opt.NameParts.End()]
		if len(parts) == 1 && !parts[0].IsExtension && parts[0].Name.String(f.Src) == "message_set_wire_format" {
			return opt.ValSpan.String(f.Src) == "true"
		}
	}
	return false
}

func (t *SymbolTable) indexMessage(fileID uint32, f *parser.ASTFile, msgIdx uint32, parentScope string, parentSymID uint32) {
	m := &f.Messages[msgIdx]
	m.IsMessageSet = isMessageSetOption(f, m)
	if m.IsMessageSet {
		for _, ri := range children(f, m.ExtensionRanges) {
			er := &f.ExtensionRanges[ri]
			if er.EndSpan.String(f.Src) == "max" {
				er.End = math.MaxInt32
			}
		}
	}
	mName := m.Name.String(f.Src)
	mFullName := joinScope(parentScope, mName)
	canonicalMsg := "." + mFullName
	msgSymID := t.addSymbol(SymMessage, fileID, parentSymID, mName, mFullName, msgIdx)

	if _, ok := t.MessageFields[canonicalMsg]; !ok {
		t.MessageFields[canonicalMsg] = make(map[string]FieldInfo, m.Fields.Count)
	}

	// Index fields
	for fi := m.Fields.Start; fi < m.Fields.End(); fi++ {
		fldIdx := f.ChildIndices[fi]
		fld := &f.Fields[fldIdx]
		fldName := fld.Name.String(f.Src)
		fldFullName := joinScope(mFullName, fldName)
		fldSymID := t.addSymbol(SymField, fileID, msgSymID, fldName, fldFullName, fldIdx)
		t.Symbols[fldSymID].TagNumber = fld.Number
		t.Symbols[fldSymID].TypeKind = fld.TypeKind
		t.Symbols[fldSymID].TypeName = fld.TypeName.String(f.Src)
		t.Symbols[fldSymID].Label = fld.Label

		info := FieldInfo{
			Name:      fldName,
			TagNumber: fld.Number,
			TypeKind:  fld.TypeKind,
			TypeName:  fld.TypeName.String(f.Src),
			Label:     fld.Label,
		}
		t.MessageFields[canonicalMsg][fldName] = info
		if fld.TypeKind == parser.TypeGroup {
			if groupName := fld.TypeSpan.String(f.Src); groupName != "" && groupName != fldName {
				if _, exists := t.MessageFields[canonicalMsg][groupName]; !exists {
					t.MessageFields[canonicalMsg][groupName] = info
				}
			}
		}
	}

	// Index nested enums
	for nei := m.NestedEnums.Start; nei < m.NestedEnums.End(); nei++ {
		enumIdx := f.ChildIndices[nei]
		t.indexEnum(fileID, f, enumIdx, mFullName, msgSymID)
	}

	// Index nested messages
	for nmi := m.NestedMessages.Start; nmi < m.NestedMessages.End(); nmi++ {
		subMsgIdx := f.ChildIndices[nmi]
		t.indexMessage(fileID, f, subMsgIdx, mFullName, msgSymID)
	}

	// Index nested extensions
	for exi := m.Extensions.Start; exi < m.Extensions.End(); exi++ {
		extIdx := f.ChildIndices[exi]
		ext := &f.Extensions[extIdx]
		extName := ext.Name.String(f.Src)
		extFullName := joinScope(mFullName, extName)
		extSymID := t.addSymbol(SymExtension, fileID, msgSymID, extName, extFullName, extIdx)
		t.Symbols[extSymID].TagNumber = ext.Number
		t.Symbols[extSymID].TypeKind = ext.TypeKind
		t.Symbols[extSymID].TypeName = ext.TypeName.String(f.Src)
		t.Symbols[extSymID].Label = ext.Label
		t.Symbols[extSymID].Extendee = ext.Extendee.String(f.Src)
	}
}
