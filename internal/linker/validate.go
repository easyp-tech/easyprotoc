package linker

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/easyp-tech/easyprotoc/parser"
)

// Validate reports the semantic errors protoc reports after names resolve:
// syntax restrictions, default value checks, enum aliases, map key types,
// MessageSet rules, use of reserved field numbers and names, JSON name
// conflicts, and extension numbers outside the extendee's ranges or used
// twice. Errors go to each file's Errors.
func (t *SymbolTable) Validate() {
	for _, f := range t.Files {
		t.validateFile(f)
	}
	t.validateExtensions()
}

// ValidateFile runs semantic validation for a single file.
func (t *SymbolTable) ValidateFile(f *parser.ASTFile) {
	if f == nil {
		return
	}
	t.validateFile(f)
	t.validateFileExtensions(f)
}

func (t *SymbolTable) validateFileExtensions(f *parser.ASTFile) {
	proto3 := f.Syntax == parser.SyntaxProto3
	for ei := range f.Extensions {
		ext := &f.Extensions[ei]
		if proto3 {
			if !ext.DefaultOpt.IsEmpty() || !ext.DefaultVal.IsEmpty() {
				pos := ext.DefaultOpt.Start
				if ext.DefaultOpt.IsEmpty() {
					pos = ext.Span.Start
				}
				semanticError(f, pos, "Explicit default values are not allowed in proto3.")
			}
			if ext.Label == parser.LabelRequired {
				semanticError(f, ext.LabelSpan.Start, "Required fields are not allowed in proto3.")
			}
			if ext.TypeKind == parser.TypeGroup {
				semanticError(f, ext.GroupKeywordSpan.Start, "Groups are not supported in proto3 syntax.")
			}
		} else if !ext.DefaultOpt.IsEmpty() || !ext.DefaultVal.IsEmpty() {
			t.validateDefault(f, ext)
		}
		validatePackedOption(f, ext)

		extendee := ext.Extendee.String(f.Src)
		symID, ok := t.ByName[strings.TrimPrefix(extendee, ".")]
		if !ok || t.Symbols[symID].Kind != SymMessage {
			continue
		}
		target := t.Symbols[symID]
		if int(target.FileID) >= len(t.Files) || t.Files[target.FileID] == nil {
			continue
		}
		tf := t.Files[target.FileID]
		targetMsg := &tf.Messages[target.NodeIndex]
		if targetMsg.IsMessageSet && (ext.Label != parser.LabelOptional || ext.TypeKind != parser.TypeMessage) {
			semanticError(f, ext.Span.Start, "Extensions of MessageSets must be optional messages.")
		}
		declared := false
		for _, ri := range children(tf, targetMsg.ExtensionRanges) {
			r := tf.ExtensionRanges[ri]
			if ext.Number >= r.Start && ext.Number < r.End {
				declared = true
				break
			}
		}
		if !declared {
			semanticError(f, ext.NumberSpan.Start, fmt.Sprintf("%q does not declare %d as an extension number.", target.FullName, ext.Number))
		}
	}
}

func (t *SymbolTable) validateFile(f *parser.ASTFile) {
	proto3 := f.Syntax == parser.SyntaxProto3
	for mi := range f.Messages {
		m := &f.Messages[mi]
		fields := children(f, m.Fields)
		if m.IsMapEntry {
			if len(fields) > 0 {
				keyFld := &f.Fields[fields[0]]
				switch keyFld.TypeKind {
				case parser.TypeFloat, parser.TypeDouble, parser.TypeBytes, parser.TypeMessage, parser.TypeGroup:
					semanticError(f, keyFld.TypeSpan.Start, "Key in map fields cannot be float/double, bytes or message types.")
				case parser.TypeEnum:
					semanticError(f, keyFld.TypeSpan.Start, "Key in map fields cannot be enum types.")
				}
			}
			continue
		}
		if m.IsMessageSet && len(fields) > 0 {
			semanticError(f, f.Fields[fields[0]].Span.Start, "MessageSets cannot have fields, only extensions.")
		}
		for _, idx := range fields {
			fld := &f.Fields[idx]
			if proto3 {
				switch {
				case !fld.DefaultOpt.IsEmpty() || !fld.DefaultVal.IsEmpty():
					pos := fld.DefaultOpt.Start
					if fld.DefaultOpt.IsEmpty() {
						pos = fld.Span.Start
					}
					semanticError(f, pos, "Explicit default values are not allowed in proto3.")
				case fld.Label == parser.LabelRequired:
					semanticError(f, fld.LabelSpan.Start, "Required fields are not allowed in proto3.")
				case fld.TypeKind == parser.TypeGroup:
					semanticError(f, fld.GroupKeywordSpan.Start, "Groups are not supported in proto3 syntax.")
				}
			} else if !fld.DefaultOpt.IsEmpty() || !fld.DefaultVal.IsEmpty() {
				t.validateDefault(f, fld)
			}
			validatePackedOption(f, fld)
			for _, ri := range children(f, m.ReservedRanges) {
				r := f.ReservedRanges[ri]
				if fld.Number >= r.Start && fld.Number < r.End {
					semanticError(f, fld.NumberSpan.Start, fmt.Sprintf("Field %q uses reserved number %d.", fld.Name.String(f.Src), fld.Number))
				}
			}
			for _, ni := range children(f, m.ReservedNames) {
				if f.ReservedNames[ni].String(f.Src) == fld.Name.String(f.Src) {
					semanticError(f, fld.Name.Start, fmt.Sprintf("Field name %q is reserved.", fld.Name.String(f.Src)))
				}
			}
		}
		if proto3 {
			for _, decl := range m.Decls {
				if decl.Kind == parser.DeclExtensionRange {
					semanticError(f, f.ExtensionRangeDecls[decl.Index].Span.Start, "Extension ranges are not allowed in proto3.")
					break
				}
			}
			if !hasLegacyJSONConflicts(f, m.Options) {
				validateJSONNames(f, fields)
			}
		}
	}
	for ei := range f.Enums {
		en := &f.Enums[ei]
		values := children(f, en.Values)
		if proto3 && len(values) > 0 && f.EnumValues[values[0]].Number != 0 {
			semanticError(f, f.EnumValues[values[0]].NumberSpan.Start, "The first enum value must be zero for open enums.")
		}
		validateEnumAliases(f, en, values)
	}
}

func hasLegacyJSONConflicts(f *parser.ASTFile, opts parser.Span32) bool {
	for _, oi := range children(f, opts) {
		opt := &f.Options[oi]
		parts := f.OptionNameParts[opt.NameParts.Start:opt.NameParts.End()]
		if len(parts) == 1 && !parts[0].IsExtension && parts[0].Name.String(f.Src) == "deprecated_legacy_json_field_conflicts" {
			return opt.ValSpan.String(f.Src) == "true"
		}
	}
	return false
}

func validateEnumAliases(f *parser.ASTFile, en *parser.EnumNode, values []uint32) {
	allowAlias := false
	for _, oi := range children(f, en.Options) {
		opt := &f.Options[oi]
		parts := f.OptionNameParts[opt.NameParts.Start:opt.NameParts.End()]
		if len(parts) == 1 && !parts[0].IsExtension && parts[0].Name.String(f.Src) == "allow_alias" {
			if opt.ValSpan.String(f.Src) == "true" {
				allowAlias = true
			}
		}
	}
	if allowAlias {
		return
	}
	seen := make(map[int32]string, len(values))
	for _, vi := range values {
		ev := &f.EnumValues[vi]
		name := ev.Name.String(f.Src)
		if first, ok := seen[ev.Number]; ok {
			semanticError(f, ev.NumberSpan.Start, fmt.Sprintf("%q uses the same enum value as %q. If this is intended, set 'option allow_alias = true;' to the enum definition.", name, first))
		} else {
			seen[ev.Number] = name
		}
	}
}

func isPackableKind(k parser.FieldTypeKind) bool {
	switch k {
	case parser.TypeDouble, parser.TypeFloat,
		parser.TypeInt64, parser.TypeUint64, parser.TypeInt32,
		parser.TypeFixed64, parser.TypeFixed32,
		parser.TypeBool, parser.TypeUint32, parser.TypeEnum,
		parser.TypeSfixed32, parser.TypeSfixed64,
		parser.TypeSint32, parser.TypeSint64:
		return true
	default:
		return false
	}
}

func validatePackedOption(f *parser.ASTFile, fld *parser.FieldNode) {
	for _, oi := range children(f, fld.Options) {
		opt := &f.Options[oi]
		parts := f.OptionNameParts[opt.NameParts.Start:opt.NameParts.End()]
		if len(parts) == 1 && !parts[0].IsExtension && parts[0].Name.String(f.Src) == "packed" && opt.ValSpan.String(f.Src) == "true" {
			if fld.Label != parser.LabelRepeated || !isPackableKind(fld.TypeKind) {
				semanticError(f, opt.Span.Start, "[packed = true] can only be specified for repeated primitive fields.")
			}
		}
	}
}

func (t *SymbolTable) validateDefault(f *parser.ASTFile, fld *parser.FieldNode) {
	pos := fld.DefaultValSpan.Start
	if pos == 0 {
		pos = fld.DefaultOpt.Start
	}
	if fld.Label == parser.LabelRepeated {
		semanticError(f, pos, "Repeated fields can't have default values.")
		return
	}
	if fld.TypeKind == parser.TypeMessage || fld.TypeKind == parser.TypeGroup {
		semanticError(f, pos, "Messages can't have default values.")
		return
	}
	defStr := fld.DefaultVal.String(f.Src)
	switch fld.TypeKind {
	case parser.TypeInt32, parser.TypeSint32, parser.TypeSfixed32:
		if fld.DefaultValKind != parser.OptionValInt {
			semanticError(f, pos, "Expected integer for field default value.")
			return
		}
		v, err := strconv.ParseInt(defStr, 10, 32)
		if err != nil || v < math.MinInt32 || v > math.MaxInt32 {
			semanticError(f, pos, "Integer out of range.")
		}
	case parser.TypeUint32, parser.TypeFixed32:
		if fld.DefaultValKind != parser.OptionValInt || strings.HasPrefix(defStr, "-") {
			semanticError(f, pos, "Expected non-negative integer for field default value.")
			return
		}
		if _, err := strconv.ParseUint(defStr, 10, 32); err != nil {
			semanticError(f, pos, "Integer out of range.")
		}
	case parser.TypeInt64, parser.TypeSint64, parser.TypeSfixed64:
		if fld.DefaultValKind != parser.OptionValInt {
			semanticError(f, pos, "Expected integer for field default value.")
			return
		}
		if _, err := strconv.ParseInt(defStr, 10, 64); err != nil {
			semanticError(f, pos, "Integer out of range.")
		}
	case parser.TypeUint64, parser.TypeFixed64:
		if fld.DefaultValKind != parser.OptionValInt || strings.HasPrefix(defStr, "-") {
			semanticError(f, pos, "Expected non-negative integer for field default value.")
			return
		}
		if _, err := strconv.ParseUint(defStr, 10, 64); err != nil {
			semanticError(f, pos, "Integer out of range.")
		}
	case parser.TypeFloat, parser.TypeDouble:
		switch fld.DefaultValKind {
		case parser.OptionValInt, parser.OptionValFloat:
		case parser.OptionValIdent:
			switch strings.ToLower(defStr) {
			case "inf", "-inf", "infinity", "-infinity", "nan", "-nan":
			default:
				semanticError(f, pos, "Expected number for field default value.")
			}
		default:
			semanticError(f, pos, "Expected number for field default value.")
		}
	case parser.TypeBool:
		if fld.DefaultValKind != parser.OptionValIdent || (defStr != "true" && defStr != "false") {
			semanticError(f, pos, "Expected \"true\" or \"false\".")
		}
	case parser.TypeString, parser.TypeBytes:
		if fld.DefaultValKind != parser.OptionValString {
			semanticError(f, pos, "Expected string for field default value.")
		}
	case parser.TypeEnum:
		if fld.DefaultValKind != parser.OptionValIdent {
			semanticError(f, pos, "Default value for an enum field must be an identifier.")
			return
		}
		enumType := fld.TypeName.String(f.Src)
		if vals, ok := t.EnumValues[enumType]; ok {
			if _, exists := vals[defStr]; !exists {
				semanticError(f, pos, fmt.Sprintf("Enum type %q has no value named %q.", strings.TrimPrefix(enumType, "."), defStr))
			}
		}
	}
}

// validateJSONNames reports fields whose default or custom JSON names collide.
func validateJSONNames(f *parser.ASTFile, fields []uint32) {
	type jsonOwner struct {
		fieldName string
		custom    bool
	}
	seen := make(map[string]jsonOwner, len(fields))
	for _, idx := range fields {
		fld := &f.Fields[idx]
		name := fld.Name.String(f.Src)
		isCustom := !fld.CustomJSONNameOpt.IsEmpty()
		jsonName := parser.JSONName(name)
		if isCustom {
			jsonName = fld.CustomJSONName.String(f.Src)
		}
		if first, ok := seen[jsonName]; ok && first.fieldName != name {
			curKind := "default"
			if isCustom {
				curKind = "custom"
			}
			firstKind := "default"
			if first.custom {
				firstKind = "custom"
			}
			semanticError(f, fld.Name.Start, fmt.Sprintf("The %s JSON name of field %q (%q) conflicts with the %s JSON name of field %q.", curKind, name, jsonName, firstKind, first.fieldName))
			continue
		}
		seen[jsonName] = jsonOwner{fieldName: name, custom: isCustom}
	}
}

// validateExtensions checks every extension number against the extendee's
// extension ranges and against earlier extensions of the same extendee.
func (t *SymbolTable) validateExtensions() {
	type extRef struct{ file, node uint32 }
	names := make(map[extRef]string)
	for _, sym := range t.Symbols {
		if sym.Kind == SymExtension {
			names[extRef{sym.FileID, sym.NodeIndex}] = sym.FullName
		}
	}
	used := make(map[ExtKey]string)
	for fileID, f := range t.Files {
		proto3 := f.Syntax == parser.SyntaxProto3
		for ei := range f.Extensions {
			ext := &f.Extensions[ei]
			if proto3 {
				if !ext.DefaultOpt.IsEmpty() || !ext.DefaultVal.IsEmpty() {
					pos := ext.DefaultOpt.Start
					if ext.DefaultOpt.IsEmpty() {
						pos = ext.Span.Start
					}
					semanticError(f, pos, "Explicit default values are not allowed in proto3.")
				}
				if ext.Label == parser.LabelRequired {
					semanticError(f, ext.LabelSpan.Start, "Required fields are not allowed in proto3.")
				}
				if ext.TypeKind == parser.TypeGroup {
					semanticError(f, ext.GroupKeywordSpan.Start, "Groups are not supported in proto3 syntax.")
				}
			} else if !ext.DefaultOpt.IsEmpty() || !ext.DefaultVal.IsEmpty() {
				t.validateDefault(f, ext)
			}
			validatePackedOption(f, ext)

			extendee := ext.Extendee.String(f.Src)
			symID, ok := t.ByName[strings.TrimPrefix(extendee, ".")]
			if !ok || t.Symbols[symID].Kind != SymMessage {
				continue
			}
			target := t.Symbols[symID]
			tf := t.Files[target.FileID]
			targetMsg := &tf.Messages[target.NodeIndex]
			if targetMsg.IsMessageSet && (ext.Label != parser.LabelOptional || ext.TypeKind != parser.TypeMessage) {
				semanticError(f, ext.Span.Start, "Extensions of MessageSets must be optional messages.")
			}
			declared := false
			for _, ri := range children(tf, targetMsg.ExtensionRanges) {
				r := tf.ExtensionRanges[ri]
				if ext.Number >= r.Start && ext.Number < r.End {
					declared = true
					break
				}
			}
			if !declared {
				semanticError(f, ext.NumberSpan.Start, fmt.Sprintf("%q does not declare %d as an extension number.", target.FullName, ext.Number))
				continue
			}
			key := ExtKey{Extendee: extendee, Tag: ext.Number}
			if first, ok := used[key]; ok {
				semanticError(f, ext.NumberSpan.Start, fmt.Sprintf("Extension number %d has already been used in %q by extension %q.", ext.Number, target.FullName, first))
				continue
			}
			used[key] = names[extRef{uint32(fileID), uint32(ei)}]
		}
	}
}

func children(f *parser.ASTFile, s parser.Span32) []uint32 {
	if s.IsEmpty() {
		return nil
	}
	return f.ChildIndices[s.Start:s.End()]
}

func semanticError(f *parser.ASTFile, offset uint32, msg string) {
	line, col := f.LineCol(offset)
	path := f.DisplayPath
	if path == "" {
		path = f.Path
	}
	f.Errors = append(f.Errors, parser.Diagnostic{Path: path, Line: line, Col: col, Message: msg, Semantic: true})
}
