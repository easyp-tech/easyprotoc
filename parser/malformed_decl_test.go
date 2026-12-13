package parser_test

import (
	"slices"
	"testing"
)

// The bad_path.proto corpus from issue #8 also has malformed enum and service
// headers. A failed header must not refer to an absent or earlier declaration.
func TestMalformedDeclarationHeaders(t *testing.T) {
	cases := []struct {
		name   string
		before string
		bad    string
		after  string
	}{
		{"enum_first", "", "enum Broken;", "enum After { ZERO = 0; }"},
		{"enum_after_enum", "enum Before { ZERO = 0; }", "enum Broken;", "enum After { ZERO = 0; }"},
		{"enum_nested", "message M {", "enum Broken;", "enum After { ZERO = 0; } }"},
		{"enum_qualified_name", "", "enum foo.Bar {}", "enum After { ZERO = 0; }"},
		{"service_first", "", "service Broken;", "service After {}"},
		{"service_after_service", "service Before {}", "service Broken;", "service After {}"},
		{"service_qualified_name", "", "service foo.Bar {}", "service After {}"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseSrc(t, tc.before+tc.bad+tc.after)
			want := parseSrc(t, tc.before+tc.after)
			if len(got.Errors) == 0 || len(want.Errors) != 0 {
				t.Fatalf("diagnostics: malformed %v, control %v", got.Errors, want.Errors)
			}
			if len(got.Enums) != len(want.Enums) || len(got.Services) != len(want.Services) || len(got.Messages) != len(want.Messages) {
				t.Fatal("malformed header changed the number of declarations")
			}
			if !slices.Equal(got.ChildIndices, want.ChildIndices) || got.TopLevelEnums != want.TopLevelEnums || !slices.Equal(got.Decls, want.Decls) {
				t.Fatalf("AST references differ: indices %v, enums %v, decls %v; want %v, %v, %v", got.ChildIndices, got.TopLevelEnums, got.Decls, want.ChildIndices, want.TopLevelEnums, want.Decls)
			}
			for i, m := range got.Messages {
				if m.NestedEnums != want.Messages[i].NestedEnums || !slices.Equal(m.Decls, want.Messages[i].Decls) {
					t.Errorf("message %d contains references to the malformed enum", i)
				}
			}
		})
	}
}
