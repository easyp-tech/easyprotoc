package protoc_test

import (
	"context"
	"errors"
	"testing"

	"github.com/easyp-tech/easyprotoc/protoc"
	"github.com/easyp-tech/easyprotoc/protoc/syntax"
)

// Malformed declarations must yield a diagnostic, not a panic, a hang or an
// index aliasing an earlier declaration.
func TestNamelessDeclarationsReportErrors(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{name: "message_first", src: `package p; message {`},
		{name: "message_after_message", src: `syntax = "proto3"; message A {} message {`},
		{name: "enum_first", src: `syntax = "proto3"; enum {`},
		{name: "service_first", src: `syntax = "proto3"; service {`},
		{name: "nested_message", src: `syntax = "proto3"; message A { message { } }`},
		{name: "nested_enum", src: `syntax = "proto3"; message A { enum { } }`},
		{name: "stray_close_brace", src: "syntax = \"proto3\";\n}\nmessage A {}\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files := protoc.MemResolver{"bad.proto": []byte(tc.src)}
			_, err := protoc.Compile(context.Background(), []string{"bad.proto"}, protoc.WithResolver(files))
			if !errors.Is(err, protoc.ErrCompilationFailed) {
				t.Fatalf("Compile error = %v, want ErrCompilationFailed", err)
			}
		})
	}
}

func TestUnclosedMapReturnsSyntaxError(t *testing.T) {
	src := []byte("message M { map<string, string x = 1; }\n")
	file, err := syntax.Parse("bad.proto", src)
	if !errors.Is(err, syntax.ErrSyntax) || file == nil {
		t.Fatalf("syntax.Parse = %v, %v; want partial file and ErrSyntax", file, err)
	}
	var diags []protoc.Diagnostic
	_, err = protoc.Compile(t.Context(), []string{"bad.proto"},
		protoc.WithResolverOnly(protoc.MemResolver{"bad.proto": src}),
		protoc.WithErrorHandler(func(d protoc.Diagnostic) { diags = append(diags, d) }))
	if !errors.Is(err, protoc.ErrCompilationFailed) {
		t.Fatalf("Compile error = %v, want ErrCompilationFailed", err)
	}
	want := protoc.Diagnostic{Path: "bad.proto", Line: 1, Col: 32, Message: "expected '>'"}
	if len(diags) != 1 || diags[0] != want {
		t.Errorf("diagnostics = %v, want %v", diags, want)
	}
}
