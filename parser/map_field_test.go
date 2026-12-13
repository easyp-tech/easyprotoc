package parser_test

import (
	"slices"
	"testing"

	"github.com/easyp-tech/easyprotoc/lexer"
	"github.com/easyp-tech/easyprotoc/parser"
)

func TestMalformedMapFieldRecovery(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{"missing_open_angle", "map string, string> broken = 1"},
		{"missing_key_type", "map<, string> broken = 1"},
		{"missing_comma", "map<string string> broken = 1"},
		{"missing_value_type", "map<string, > broken = 1"},
		{"missing_close_angle", "map<string, string broken = 1"},
		{"missing_name", "map<string, string> = 1"},
		{"missing_equals", "map<string, string> broken 1"},
		{"missing_number", "map<string, string> broken ="},
		{"repeated_errors", "map<; map<string, string broken = 1"},
	}
	contexts := []struct {
		name   string
		before string
		after  string
	}{
		{"first_field", "message M {", "}"},
		{"after_field", "message M { optional string before = 1;", "}"},
		{"after_map", "message M { map<string, int32> before = 1;", "}"},
		{"after_message", "message Before { optional int32 id = 1; } message M {", "}"},
		{"nested_message", "message Outer { optional int32 id = 1; message M {", "} optional int32 tail = 2; }"},
	}
	for _, tc := range cases {
		for _, ctx := range contexts {
			t.Run(tc.name+"/"+ctx.name, func(t *testing.T) {
				suffix := "optional string following = 2; map<string, int32> kept = 3;" + ctx.after + " message After {}"
				want := parseSrc(t, ctx.before+suffix)
				if len(want.Errors) != 0 {
					t.Fatalf("invalid control input: %v", want.Errors)
				}
				got := parseBrokenMap(t, ctx.before+tc.src+";"+suffix)
				assertMapAST(t, got, want)
				for _, d := range got.Errors {
					if d.Semantic {
						t.Errorf("unexpected semantic diagnostic after recovery: %v", d)
					}
				}
			})
		}
	}
}

func TestMalformedMapFieldBoundaries(t *testing.T) {
	// Each prefix stops at a different early return. A closing brace belongs to
	// the enclosing message; EOF must terminate recovery without adding nodes.
	prefixes := []string{
		"map", "map<", "map<string", "map<string,", "map<string, string",
		"map<string, string>", "map<string, string> broken", "map<string, string> broken =",
	}
	for _, prefix := range prefixes {
		t.Run(prefix, func(t *testing.T) {
			t.Run("close_brace", func(t *testing.T) {
				got := parseBrokenMap(t, "message Outer { message M {"+prefix+"} optional int32 tail = 1; } message After {}")
				want := parseSrc(t, "message Outer { message M {} optional int32 tail = 1; } message After {}")
				assertMapAST(t, got, want)
			})
			t.Run("eof", func(t *testing.T) {
				got := parseBrokenMap(t, "message M {"+prefix)
				want := parseSrc(t, "message M {}")
				assertMapAST(t, got, want)
			})
		})
	}
}

func TestMapFieldWithDiagnosticsKeepsValidIndices(t *testing.T) {
	// Errors after the field header can leave a partial but structurally valid
	// map. The success flag reports whether nodes exist, not whether errors exist.
	cases := []struct {
		name string
		src  string
		want string
	}{
		{"missing_semicolon", "message M { map<string, string> kept = 1 optional int32 after = 2; }", "message M { map<string, string> kept = 1; optional int32 after = 2; }"},
		{"bad_option", "message M { map<string, string> kept = 1 [deprecated = ]; optional int32 after = 2; }", "message M { map<string, string> kept = 1; optional int32 after = 2; }"},
		{"eof", "message M { map<string, string> kept = 1", "message M { map<string, string> kept = 1; }"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertMapAST(t, parseBrokenMap(t, tc.src), parseSrc(t, tc.want))
		})
	}
}

func TestUnclosedMapDiagnostic(t *testing.T) {
	ast := parseBrokenMap(t, "message M { map<string, string x = 1; }\n")
	want := parser.Diagnostic{Path: "map.proto", Line: 1, Col: 32, Message: "expected '>'"}
	if !slices.Equal(ast.Errors, []parser.Diagnostic{want}) {
		t.Errorf("diagnostics = %v, want %v", ast.Errors, want)
	}
	assertMapAST(t, ast, parseSrc(t, "message M {}"))
}

func parseBrokenMap(t *testing.T, src string) *parser.ASTFile {
	t.Helper()
	b := []byte(src)
	ts := lexer.NewTokenStream(64, 16)
	if err := lexer.Lex(b, ts); err != nil {
		t.Fatalf("lex failed: %v", err)
	}
	ast, err := parser.NewParser(b, ts, "map.proto").ParseFile()
	if err == nil || ast == nil || len(ast.Errors) == 0 {
		t.Fatalf("expected a partial AST and parse error, got AST %v, error %v", ast, err)
	}
	return ast
}

// Inserting a malformed map must preserve the same node ownership, declaration
// order and map desugaring as the control input, ignoring source positions.
func assertMapAST(t *testing.T, got, want *parser.ASTFile) {
	t.Helper()
	if len(got.Messages) != len(want.Messages) || len(got.Fields) != len(want.Fields) {
		t.Fatalf("messages/fields = %d/%d, want %d/%d", len(got.Messages), len(got.Fields), len(want.Messages), len(want.Fields))
	}
	if !slices.Equal(got.ChildIndices, want.ChildIndices) || got.TopLevelMessages != want.TopLevelMessages || !slices.Equal(got.Decls, want.Decls) {
		t.Fatalf("AST references differ: indices %v, top-level %v, decls %v; want %v, %v, %v", got.ChildIndices, got.TopLevelMessages, got.Decls, want.ChildIndices, want.TopLevelMessages, want.Decls)
	}
	for i, m := range got.Messages {
		w := want.Messages[i]
		if m.Name.String(got.Src) != w.Name.String(want.Src) || m.IsMapEntry != w.IsMapEntry || m.Fields != w.Fields || m.NestedMessages != w.NestedMessages || !slices.Equal(m.Decls, w.Decls) {
			t.Errorf("message %d differs: name %q, fields %v, nested messages %v, decls %v", i, m.Name.String(got.Src), m.Fields, m.NestedMessages, m.Decls)
		}
	}
	for i, f := range got.Fields {
		w := want.Fields[i]
		if f.Name.String(got.Src) != w.Name.String(want.Src) || f.TypeName.String(got.Src) != w.TypeName.String(want.Src) || f.Number != w.Number || f.Label != w.Label || f.TypeKind != w.TypeKind || f.OneofIndex != w.OneofIndex {
			t.Errorf("field %d differs: name %q, type %q, number %d, label %v, kind %v, oneof %d", i, f.Name.String(got.Src), f.TypeName.String(got.Src), f.Number, f.Label, f.TypeKind, f.OneofIndex)
		}
	}
}
