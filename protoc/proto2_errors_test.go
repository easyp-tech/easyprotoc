package protoc

import (
	"errors"
	"strings"
	"testing"
)

func TestProto2ValidationErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		source  string
		wantSub string
	}{
		{
			name:    "missing field label in proto2 message",
			source:  `syntax = "proto2"; message M { int32 a = 1; }`,
			wantSub: `Expected "required", "optional", or "repeated".`,
		},
		{
			name:    "missing field label in proto2 extend",
			source:  `syntax = "proto2"; message M { extensions 100 to 200; } extend M { int32 a = 100; }`,
			wantSub: `Expected "required", "optional", or "repeated".`,
		},
		{
			name:    "lowercase group name",
			source:  `syntax = "proto2"; message M { optional group badName = 1 { optional int32 a = 1; } }`,
			wantSub: `Group names must start with a capital letter.`,
		},
		{
			name:    "label inside oneof",
			source:  `syntax = "proto2"; message M { oneof o { repeated int32 a = 1; } }`,
			wantSub: `Fields in oneofs must not have labels`,
		},
		{
			name:    "default on repeated field",
			source:  `syntax = "proto2"; message M { repeated int32 a = 1 [default = 1]; }`,
			wantSub: `Repeated fields can't have default values.`,
		},
		{
			name:    "default on message field",
			source:  `syntax = "proto2"; message S {} message M { optional S s = 1 [default = 1]; }`,
			wantSub: `Messages can't have default values.`,
		},
		{
			name:    "int32 default out of range",
			source:  `syntax = "proto2"; message M { optional int32 a = 1 [default = 2147483648]; }`,
			wantSub: `Integer out of range.`,
		},
		{
			name:    "unknown enum default value",
			source:  `syntax = "proto2"; enum E { A = 0; } message M { optional E e = 1 [default = B]; }`,
			wantSub: `Enum type "E" has no value named "B".`,
		},
		{
			name:    "numeric enum default value",
			source:  `syntax = "proto2"; enum E { A = 0; } message M { optional E e = 1 [default = 0]; }`,
			wantSub: `Default value for an enum field must be an identifier.`,
		},
		{
			name:    "duplicate enum number without allow_alias",
			source:  `syntax = "proto2"; enum E { A = 0; B = 0; }`,
			wantSub: `allow_alias = true`,
		},
		{
			name:    "packed true on repeated string",
			source:  `syntax = "proto2"; message M { repeated string s = 1 [packed = true]; }`,
			wantSub: `[packed = true] can only be specified for repeated primitive fields.`,
		},
		{
			name:    "packed true on optional int32",
			source:  `syntax = "proto2"; message M { optional int32 a = 1 [packed = true]; }`,
			wantSub: `[packed = true] can only be specified for repeated primitive fields.`,
		},
		{
			name:    "invalid float map key",
			source:  `syntax = "proto2"; message M { map<float, int32> m = 1; }`,
			wantSub: `Key in map fields cannot be float/double, bytes or message types.`,
		},
		{
			name:    "invalid enum map key",
			source:  `syntax = "proto2"; enum E { A = 0; } message M { map<E, int32> m = 1; }`,
			wantSub: `Key in map fields cannot be enum types.`,
		},
		{
			name:    "MessageSet with regular field",
			source:  `syntax = "proto2"; message M { option message_set_wire_format = true; optional int32 a = 1; extensions 4 to max; }`,
			wantSub: `MessageSets cannot have fields, only extensions.`,
		},
		{
			name:    "MessageSet with primitive extension",
			source:  `syntax = "proto2"; message M { option message_set_wire_format = true; extensions 4 to max; } extend M { optional int32 a = 100; }`,
			wantSub: `Extensions of MessageSets must be optional messages.`,
		},
		{
			name: "C++ scope shadowing hides outer package symbol",
			source: `syntax = "proto3";
package p;
message Outer {
  message c {}
  message M { c.X f = 1; }
}
message c { message X {} }`,
			wantSub: `is not defined.`,
		},
		{
			name:    "proto3 custom json_name collision",
			source:  `syntax = "proto3"; message M { int32 a = 1 [json_name = "b"]; int32 b = 2; }`,
			wantSub: `conflicts with the custom JSON name`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var diags []string
			_, err := Compile(
				t.Context(),
				[]string{"err.proto"},
				WithResolverOnly(MemResolver{"err.proto": []byte(tc.source)}),
				WithErrorHandler(func(d Diagnostic) {
					diags = append(diags, d.Message)
				}),
			)
			if !errors.Is(err, ErrCompilationFailed) {
				t.Fatalf("Compile err = %v, want ErrCompilationFailed", err)
			}
			joined := strings.Join(diags, "\n")
			if !strings.Contains(joined, tc.wantSub) {
				t.Errorf("diagnostics:\n%s\nwant substring %q", joined, tc.wantSub)
			}
		})
	}
}
