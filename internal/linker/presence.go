package linker

import "github.com/easyp-tech/easyprotoc/parser"

// fieldFeatures holds the two features that change how an option value is
// encoded: whether a singular field tracks presence and whether a repeated
// scalar is packed. protoc serializes message-typed option values through a
// DynamicMessage, so a zero in a field without presence is dropped and a
// packed field is written as one length-delimited run.
type fieldFeatures struct {
	implicit bool
	packed   bool
}

func fileFeatures(f *parser.ASTFile) fieldFeatures {
	switch f.Syntax {
	case parser.SyntaxProto3:
		return fieldFeatures{implicit: true, packed: true}
	case parser.SyntaxEditions:
		return applyFeatures(f, children(f, f.FileOptions), fieldFeatures{packed: true})
	default:
		return fieldFeatures{}
	}
}

// applyFeatures applies `features.field_presence` and
// `features.repeated_field_encoding`, written either as dotted options or as
// a `features = { ... }` literal, on top of the inherited features.
func applyFeatures(f *parser.ASTFile, opts []uint32, base fieldFeatures) fieldFeatures {
	if f.Syntax != parser.SyntaxEditions {
		return base
	}
	for _, oi := range opts {
		opt := &f.Options[oi]
		parts := f.OptionNameParts[opt.NameParts.Start:opt.NameParts.End()]
		if len(parts) == 0 || parts[0].IsExtension || parts[0].Name.String(f.Src) != "features" {
			continue
		}
		if len(parts) == 2 && !parts[1].IsExtension {
			base = applyFeature(base, parts[1].Name.String(f.Src), opt.ValSpan.String(f.Src))
			continue
		}
		if len(parts) == 1 && opt.ValKind == parser.OptionValAggregate {
			for _, si := range children(f, opt.SubOptions) {
				sub := &f.Options[si]
				subParts := f.OptionNameParts[sub.NameParts.Start:sub.NameParts.End()]
				if len(subParts) == 1 && !subParts[0].IsExtension {
					base = applyFeature(base, subParts[0].Name.String(f.Src), sub.ValSpan.String(f.Src))
				}
			}
		}
	}
	return base
}

func applyFeature(base fieldFeatures, name, value string) fieldFeatures {
	switch name {
	case "field_presence":
		base.implicit = value == "IMPLICIT"
	case "repeated_field_encoding":
		base.packed = value == "PACKED"
	}
	return base
}

// fieldEncoding resolves the features of one field declared with the given
// inherited features.
func fieldEncoding(f *parser.ASTFile, fld *parser.FieldNode, inherited fieldFeatures, mapEntry bool) (implicit, packed bool) {
	opts := children(f, fld.Options)
	resolved := applyFeatures(f, opts, inherited)
	message := fld.TypeKind == parser.TypeMessage || fld.TypeKind == parser.TypeGroup
	if fld.Label == parser.LabelRepeated {
		if message || fld.TypeKind == parser.TypeString || fld.TypeKind == parser.TypeBytes {
			return false, false
		}
		packed = resolved.packed
		if f.Syntax != parser.SyntaxEditions {
			for _, oi := range opts {
				opt := &f.Options[oi]
				parts := f.OptionNameParts[opt.NameParts.Start:opt.NameParts.End()]
				if len(parts) == 1 && !parts[0].IsExtension && parts[0].Name.String(f.Src) == "packed" {
					packed = opt.ValSpan.String(f.Src) == "true"
				}
			}
		}
		return false, packed
	}
	if message || mapEntry || fld.Proto3Optional || fld.OneofIndex >= 0 || !fld.Extendee.IsEmpty() {
		return false, false
	}
	return resolved.implicit, false
}
