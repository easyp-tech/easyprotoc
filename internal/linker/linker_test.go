package linker_test

import (
	"testing"

	"github.com/easyp-tech/easyprotoc/internal/linker"
	"github.com/easyp-tech/easyprotoc/lexer"
	"github.com/easyp-tech/easyprotoc/parser"
)

func parseTestFile(t *testing.T, path string, content string) *parser.ASTFile {
	t.Helper()
	src := []byte(content)
	ts := lexer.NewTokenStream(len(src)/8+16, len(src)/32+16)
	if err := lexer.Lex(src, ts); err != nil {
		t.Fatalf("lex failed for %s: %v", path, err)
	}
	p := parser.NewParser(src, ts, path)
	ast, err := p.ParseFile()
	if err != nil {
		t.Fatalf("parse failed for %s: %v", path, err)
	}
	return ast
}

func TestLinkerVisibilityAndResolution(t *testing.T) {
	// File 1: defines an enum
	f1 := parseTestFile(t, "common/enums.proto", `
syntax = "proto3";
package common;

enum Status {
    STATUS_UNSPECIFIED = 0;
    STATUS_ACTIVE = 1;
}
`)

	// File 2: publicly re-exports File 1
	f2 := parseTestFile(t, "common/all.proto", `
syntax = "proto3";
package common;

import public "common/enums.proto";
`)

	// File 3: imports File 2 (transitive public visibility to File 1)
	f3 := parseTestFile(t, "service/app.proto", `
syntax = "proto3";
package service;

import "common/all.proto";

message Account {
    common.Status status = 1;
}
`)

	// File 4: does NOT import anything
	f4 := parseTestFile(t, "other/isolated.proto", `
syntax = "proto3";
package other;

message Isolated {
    common.Status status = 1;
}
`)

	files := []*parser.ASTFile{f1, f2, f3, f4}
	fileMap := map[string]*parser.ASTFile{
		"common/enums.proto":   f1,
		"common/all.proto":     f2,
		"service/app.proto":    f3,
		"other/isolated.proto": f4,
	}

	table := linker.NewSymbolTable(files, fileMap)
	table.ResolveTypes()

	f1ID := table.FileIDs["common/enums.proto"]
	f2ID := table.FileIDs["common/all.proto"]
	f3ID := table.FileIDs["service/app.proto"]
	f4ID := table.FileIDs["other/isolated.proto"]

	// Test visibility bitsets
	if !table.Vis.IsVisible(f3ID, f1ID) {
		t.Errorf("expected f3 (service/app.proto) to see f1 (common/enums.proto) via transitive public import")
	}
	if !table.Vis.IsVisible(f3ID, f2ID) {
		t.Errorf("expected f3 to see f2")
	}
	if table.Vis.IsVisible(f4ID, f1ID) {
		t.Errorf("expected f4 to NOT see f1")
	}

	// Verify f3 Account.status field was resolved to TypeEnum
	if len(f3.Messages) != 1 {
		t.Fatalf("expected 1 message in f3, got %d", len(f3.Messages))
	}
	accMsg := &f3.Messages[0]
	if accMsg.Fields.Count != 1 {
		t.Fatalf("expected 1 field in Account, got %d", accMsg.Fields.Count)
	}
	statusFld := &f3.Fields[f3.ChildIndices[accMsg.Fields.Start]]
	if statusFld.TypeKind != parser.TypeEnum {
		t.Errorf("expected status field to have TypeEnum, got %v", statusFld.TypeKind)
	}
	if statusFld.TypeName.String(f3.Src) != ".common.Status" {
		t.Errorf("expected typeName .common.Status, got %q", statusFld.TypeName.String(f3.Src))
	}
}

func TestCardImageFillResolution(t *testing.T) {
	fImage := parseTestFile(t, "google/actions/sdk/v2/conversation/prompt/content/image.proto", `
syntax = "proto3";
package google.actions.sdk.v2.conversation;

message Image {
  enum ImageFill {
    UNSPECIFIED = 0;
    GRAY = 1;
  }
  string url = 1;
}
`)

	fCard := parseTestFile(t, "google/actions/sdk/v2/conversation/prompt/content/card.proto", `
syntax = "proto3";
package google.actions.sdk.v2.conversation;

import "google/actions/sdk/v2/conversation/prompt/content/image.proto";

message Card {
  Image.ImageFill image_fill = 5;
}
`)

	files := []*parser.ASTFile{fImage, fCard}
	fileMap := map[string]*parser.ASTFile{
		"google/actions/sdk/v2/conversation/prompt/content/image.proto": fImage,
		"google/actions/sdk/v2/conversation/prompt/content/card.proto":  fCard,
	}

	table := linker.NewSymbolTable(files, fileMap)
	table.ResolveTypes()

	cardMsg := &fCard.Messages[0]
	fld := &fCard.Fields[fCard.ChildIndices[cardMsg.Fields.Start]]
	t.Logf("fld.TypeKind = %v, fld.TypeName = %q", fld.TypeKind, fld.TypeName.String(fCard.Src))
	if fld.TypeKind != parser.TypeEnum {
		t.Errorf("expected TypeEnum, got %v", fld.TypeKind)
	}
	if fld.TypeName.String(fCard.Src) != ".google.actions.sdk.v2.conversation.Image.ImageFill" {
		t.Errorf("expected .google.actions.sdk.v2.conversation.Image.ImageFill, got %q", fld.TypeName.String(fCard.Src))
	}
}

func TestCrossFileFieldEncodingFollowsTheResolvedType(t *testing.T) {
	t.Parallel()
	fOther := parseTestFile(t, "other.proto", `
syntax = "proto3";
package other;

message Item { int32 a = 1; }
enum Kind { KIND_UNSPECIFIED = 0; }
`)
	fMain := parseTestFile(t, "main.proto", `
syntax = "proto3";
package main;

import "other.proto";

message Box {
  other.Item item = 1;
  repeated other.Item items = 2;
  other.Kind kind = 3;
  repeated other.Kind kinds = 4;
  .other.Kind fqn_kind = 5;
  repeated .other.Kind fqn_kinds = 6;
  extensions 100 to 199;
}

extend Box {
  repeated other.Item ext_items = 100;
  repeated other.Kind ext_kinds = 101;
  repeated .other.Kind ext_fqn_kinds = 102;
}
`)
	files := []*parser.ASTFile{fOther, fMain}
	table := linker.NewSymbolTable(files, map[string]*parser.ASTFile{"other.proto": fOther, "main.proto": fMain})
	table.ResolveTypes()

	fields := table.MessageFields[".main.Box"]
	cases := []struct {
		name             string
		implicit, packed bool
	}{
		{"item", false, false},
		{"items", false, false},
		{"kind", true, false},
		{"kinds", false, true},
		{"fqn_kind", true, false},
		{"fqn_kinds", false, true},
	}
	for _, tc := range cases {
		info := fields[tc.name]
		if info.Implicit != tc.implicit || info.IsPacked != tc.packed {
			t.Errorf("field %s: implicit=%v packed=%v, want implicit=%v packed=%v", tc.name, info.Implicit, info.IsPacked, tc.implicit, tc.packed)
		}
		sym := table.Symbols[table.ByName["main.Box."+tc.name]]
		if sym.IsPacked != tc.packed || sym.TypeKind != info.TypeKind {
			t.Errorf("field symbol %s: packed=%v kind=%v, want packed=%v kind=%v", tc.name, sym.IsPacked, sym.TypeKind, tc.packed, info.TypeKind)
		}
	}
	for name, packed := range map[string]bool{"main.ext_items": false, "main.ext_kinds": true, "main.ext_fqn_kinds": true} {
		if sym := table.Symbols[table.ByName[name]]; sym.IsPacked != packed {
			t.Errorf("extension %s: packed=%v, want %v", name, sym.IsPacked, packed)
		}
	}
}

func TestResolveGroupsMapsServicesAndNestedExtend(t *testing.T) {
	t.Parallel()
	f := parseTestFile(t, "test.proto", `
syntax = "proto2";
package test.pkg;

message Ping {}
message Pong {}
message Foo { extensions 100 to 200; }
message T {}

message Outer {
  message Foo { extensions 100 to 200; }
  message T {}
  extend Foo {
    optional T t = 101;
    optional group ExtGroup = 102 {
      optional int32 x = 1;
    }
  }
  optional group MyGroup = 1 {
    optional int32 a = 1;
  }
  map<string, int32> dict = 2;
}

service TestService {
  rpc Exchange(Ping) returns (Pong);
}
`)
	table := linker.NewSymbolTable([]*parser.ASTFile{f}, map[string]*parser.ASTFile{"test.proto": f})
	table.ResolveTypes()
	table.Validate()

	if len(f.Errors) > 0 {
		t.Fatalf("unexpected linker errors: %v", f.Errors)
	}
	if got := f.Methods[0].InputType.String(f.Src); got != ".test.pkg.Ping" {
		t.Errorf("method input = %q, want .test.pkg.Ping", got)
	}
	if got := f.Methods[0].OutputType.String(f.Src); got != ".test.pkg.Pong" {
		t.Errorf("method output = %q, want .test.pkg.Pong", got)
	}
	for i := range f.Fields {
		fld := &f.Fields[i]
		switch fld.Name.String(f.Src) {
		case "dict":
			if got := fld.TypeName.String(f.Src); got != ".test.pkg.Outer.DictEntry" {
				t.Errorf("dict type = %q, want .test.pkg.Outer.DictEntry", got)
			}
		case "mygroup":
			if fld.TypeKind != parser.TypeGroup {
				t.Errorf("mygroup kind = %v, want TypeGroup", fld.TypeKind)
			}
			if got := fld.TypeName.String(f.Src); got != ".test.pkg.Outer.MyGroup" {
				t.Errorf("mygroup type = %q, want .test.pkg.Outer.MyGroup", got)
			}
		}
	}
	for i := range f.Extensions {
		ext := &f.Extensions[i]
		if got := ext.Extendee.String(f.Src); got != ".test.pkg.Outer.Foo" {
			t.Errorf("ext %s extendee = %q, want .test.pkg.Outer.Foo", ext.Name.String(f.Src), got)
		}
		switch ext.Name.String(f.Src) {
		case "t":
			if got := ext.TypeName.String(f.Src); got != ".test.pkg.Outer.T" {
				t.Errorf("ext t type = %q, want .test.pkg.Outer.T", got)
			}
		case "extgroup":
			if ext.TypeKind != parser.TypeGroup {
				t.Errorf("extgroup kind = %v, want TypeGroup", ext.TypeKind)
			}
			if got := ext.TypeName.String(f.Src); got != ".test.pkg.Outer.ExtGroup" {
				t.Errorf("extgroup type = %q, want .test.pkg.Outer.ExtGroup", got)
			}
		}
	}
}
