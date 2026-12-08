package protoc_test

import (
	"context"
	"strings"
	"testing"

	"github.com/easyp-tech/easyprotoc/protoc"
)

func posOf(t *testing.T, src, needle string) protoc.LSPPosition {
	t.Helper()
	idx := strings.Index(src, needle)
	if idx < 0 {
		t.Fatalf("needle %q not found in source", needle)
	}
	return protoc.ByteOffsetToPosition([]byte(src), uint32(idx+1))
}

func TestLSPSessionResolverAndStandardImports(t *testing.T) {
	typesProto := `syntax = "proto3";
package acme.common;

// User status enumeration.
enum Status {
  STATUS_UNSPECIFIED = 0;
  STATUS_ACTIVE = 1;
}

// Address holds postal details.
message Address {
  string city = 1; // City name.
}
`
	userProto := `syntax = "proto3";
package acme.user;

import "google/protobuf/timestamp.proto";
import "acme/common/types.proto";

// User represents an account.
message User {
  string id = 1;
  acme.common.Status status = 2;
  map<string, acme.common.Address> addresses = 3;
  google.protobuf.Timestamp created_at = 4;

  oneof contact {
    string email = 5;
    string phone = 6;
  }

  message Meta {
    string tag = 1;
  }
  Meta meta = 7;
}

service UserService {
  // Fetch a single user.
  rpc GetUser(User) returns (User);
}
`
	mem := protoc.MemResolver{
		"acme/common/types.proto": []byte(typesProto),
		"acme/user/user.proto":    []byte(userProto),
	}

	sess, err := protoc.NewLSPSession(
		context.Background(),
		[]string{"acme/user/user.proto", "acme/common/types.proto"},
		protoc.WithResolverOnly(mem),
		protoc.WithStandardImports(true),
	)
	if err != nil {
		t.Fatalf("NewLSPSession failed: %v", err)
	}

	if diags := sess.FileDiagnostics("acme/user/user.proto"); len(diags) != 0 {
		t.Fatalf("unexpected diagnostics in user.proto: %+v", diags)
	}
	if diags := sess.FileDiagnostics("acme/common/types.proto"); len(diags) != 0 {
		t.Fatalf("unexpected diagnostics in types.proto: %+v", diags)
	}

	// Go-to-definition on enum field type -> acme/common/types.proto
	locs, ok := sess.DefinitionAt("acme/user/user.proto", posOf(t, userProto, "acme.common.Status"))
	if !ok || len(locs) != 1 || locs[0].Path != "acme/common/types.proto" {
		t.Fatalf("DefinitionAt(Status) = %+v, %v", locs, ok)
	}
	if locs[0].Range.Start.Line != 4 {
		t.Fatalf("expected Status on line 4, got %+v", locs[0].Range)
	}

	// Hover on enum field type includes doc comment across repeated calls
	for call := 0; call < 2; call++ {
		hov, ok := sess.HoverAt("acme/user/user.proto", posOf(t, userProto, "acme.common.Status"))
		if !ok {
			t.Fatalf("call %d: HoverAt(Status) returned false", call)
		}
		if !strings.Contains(hov.Markdown, "enum acme.common.Status") {
			t.Fatalf("call %d: unexpected hover markdown: %s", call, hov.Markdown)
		}
		if !strings.Contains(hov.Markdown, "User status enumeration.") {
			t.Fatalf("call %d: expected doc comment in hover markdown: %s", call, hov.Markdown)
		}
	}

	// Go-to-definition on map<string, ValueType> value type
	locs, ok = sess.DefinitionAt("acme/user/user.proto", posOf(t, userProto, "acme.common.Address"))
	if !ok || len(locs) != 1 || locs[0].Path != "acme/common/types.proto" {
		t.Fatalf("DefinitionAt(Address in map) = %+v, %v", locs, ok)
	}
	hov, ok := sess.HoverAt("acme/user/user.proto", posOf(t, userProto, "acme.common.Address"))
	if !ok || !strings.Contains(hov.Markdown, "Address holds postal details.") {
		t.Fatalf("HoverAt(Address) = %+v, %v", hov, ok)
	}

	// Trailing doc comment on field
	hov, ok = sess.HoverAt("acme/common/types.proto", posOf(t, typesProto, "city"))
	if !ok || !strings.Contains(hov.Markdown, "City name.") {
		t.Fatalf("HoverAt(city trailing comment) = %+v, %v", hov, ok)
	}

	// Go-to-definition into standard WKT google/protobuf/timestamp.proto
	locs, ok = sess.DefinitionAt("acme/user/user.proto", posOf(t, userProto, "google.protobuf.Timestamp"))
	if !ok || len(locs) != 1 || locs[0].Path != "google/protobuf/timestamp.proto" {
		t.Fatalf("DefinitionAt(Timestamp) = %+v, %v", locs, ok)
	}

	// Go-to-definition on import path itself
	locs, ok = sess.DefinitionAt("acme/user/user.proto", posOf(t, userProto, "acme/common/types.proto"))
	if !ok || len(locs) != 1 || locs[0].Path != "acme/common/types.proto" {
		t.Fatalf("DefinitionAt(import) = %+v, %v", locs, ok)
	}

	// Go-to-definition on nested message field type
	locs, ok = sess.DefinitionAt("acme/user/user.proto", posOf(t, userProto, "Meta meta"))
	if !ok || len(locs) != 1 || locs[0].Path != "acme/user/user.proto" {
		t.Fatalf("DefinitionAt(Meta) = %+v, %v", locs, ok)
	}

	// Go-to-definition and hover on RPC input type & method
	locs, ok = sess.DefinitionAt("acme/user/user.proto", posOf(t, userProto, "(User)"))
	if !ok || len(locs) != 1 || locs[0].Path != "acme/user/user.proto" {
		t.Fatalf("DefinitionAt(RPC input) = %+v, %v", locs, ok)
	}
	hov, ok = sess.HoverAt("acme/user/user.proto", posOf(t, userProto, "GetUser"))
	if !ok || !strings.Contains(hov.Markdown, "Fetch a single user.") || !strings.Contains(hov.Markdown, "rpc acme.user.UserService.GetUser") {
		t.Fatalf("HoverAt(GetUser) = %+v, %v", hov, ok)
	}

	// DocumentSymbols: no synthetic map entry, oneof contains email & phone
	syms := sess.DocumentSymbols("acme/user/user.proto")
	if len(syms) != 3 { // package + User + UserService
		t.Fatalf("expected 3 top-level symbols, got %d: %+v", len(syms), syms)
	}
	userSym := syms[1]
	if userSym.Name != "User" || userSym.Kind != protoc.LSPSymbolStruct {
		t.Fatalf("unexpected User symbol: %+v", userSym)
	}
	var foundContact bool
	for _, ch := range userSym.Children {
		if strings.HasSuffix(ch.Name, "Entry") {
			t.Fatalf("synthetic map entry leaked into DocumentSymbols: %+v", ch)
		}
		if ch.Name == "contact" {
			foundContact = true
			if len(ch.Children) != 2 || ch.Children[0].Name != "email" || ch.Children[1].Name != "phone" {
				t.Fatalf("unexpected oneof children: %+v", ch.Children)
			}
		}
	}
	if !foundContact {
		t.Fatalf("oneof contact missing from User children: %+v", userSym.Children)
	}
}

func TestLSPSessionFaultToleranceAndIncrementalEdits(t *testing.T) {
	baseProto := `syntax = "proto3";
package demo;

message Alpha {
  string id = 1;
}
`
	consumerProto := `syntax = "proto3";
package demo;

import "base.proto";

message Consumer {
  Alpha alpha = 1;
}
`
	brokenInitProto := `syntax = "proto3";
package demo;

message Broken {
  string x =
}
`
	mem := protoc.MemResolver{
		"base.proto":     []byte(baseProto),
		"consumer.proto": []byte(consumerProto),
		"broken.proto":   []byte(brokenInitProto),
	}

	sess, err := protoc.NewLSPSession(
		context.Background(),
		[]string{"base.proto", "consumer.proto", "broken.proto"},
		protoc.WithResolverOnly(mem),
	)
	if err != nil {
		t.Fatalf("NewLSPSession should tolerate broken files, got err: %v", err)
	}
	if len(sess.FileDiagnostics("broken.proto")) == 0 {
		t.Fatalf("expected diagnostics for broken.proto")
	}
	if len(sess.FileDiagnostics("consumer.proto")) != 0 {
		t.Fatalf("expected valid consumer.proto despite sibling broken.proto: %+v", sess.FileDiagnostics("consumer.proto"))
	}

	// Introduce a syntax error into consumer.proto via UpsertFile:
	// diagnostics must report the error, while last valid AST still serves Hover/Definition.
	brokenConsumer := `syntax = "proto3";
package demo;

import "base.proto";

message Consumer {
  Alpha alpha = 1;
  string incomplete =
}
`
	diags, err := sess.UpsertFile(context.Background(), "consumer.proto", []byte(brokenConsumer))
	if err != nil {
		t.Fatalf("UpsertFile failed: %v", err)
	}
	if len(diags) == 0 {
		t.Fatalf("expected syntax diagnostic for broken consumer.proto")
	}
	locs, ok := sess.DefinitionAt("consumer.proto", posOf(t, consumerProto, "Alpha alpha"))
	if !ok || len(locs) != 1 || locs[0].Path != "base.proto" {
		t.Fatalf("expected DefinitionAt to survive syntax error using previous valid AST, got %+v, %v", locs, ok)
	}

	// Fix consumer.proto -> diagnostics clear.
	diags, err = sess.UpsertFile(context.Background(), "consumer.proto", []byte(consumerProto))
	if err != nil {
		t.Fatalf("UpsertFile fix failed: %v", err)
	}
	if len(diags) != 0 {
		t.Fatalf("expected cleared diagnostics, got %+v", diags)
	}

	// Rename Alpha -> Beta in base.proto -> consumer.proto direct importer is re-validated.
	renamedBase := `syntax = "proto3";
package demo;

message Beta {
  string id = 1;
}
`
	diags, err = sess.UpsertFile(context.Background(), "base.proto", []byte(renamedBase))
	if err != nil {
		t.Fatalf("UpsertFile rename failed: %v", err)
	}
	if len(diags) != 0 {
		t.Fatalf("unexpected diagnostics in renamed base.proto: %+v", diags)
	}
	consumerDiags := sess.FileDiagnostics("consumer.proto")
	if len(consumerDiags) == 0 {
		t.Fatalf("expected consumer.proto to fail validation after Alpha was renamed")
	}

	// CloseOverlay on base.proto reverts to mem resolver (Alpha restored) and clears consumer.proto error.
	diags, err = sess.CloseOverlay(context.Background(), "base.proto")
	if err != nil {
		t.Fatalf("CloseOverlay failed: %v", err)
	}
	if len(diags) != 0 {
		t.Fatalf("unexpected diagnostics after CloseOverlay: %+v", diags)
	}
	if got := sess.FileDiagnostics("consumer.proto"); len(got) != 0 {
		t.Fatalf("expected consumer.proto diagnostics cleared after revert, got %+v", got)
	}
}

func TestLSPSessionEmptyInitAndDynamicUpsert(t *testing.T) {
	extraProto := `syntax = "proto3";
package extra;

message Helper {
  int32 n = 1;
}
`
	mem := protoc.MemResolver{
		"extra.proto": []byte(extraProto),
	}

	sess, err := protoc.NewLSPSession(
		context.Background(),
		nil,
		protoc.WithResolverOnly(mem),
		protoc.WithStandardImports(true),
	)
	if err != nil {
		t.Fatalf("NewLSPSession(nil) failed: %v", err)
	}

	doc := `syntax = "proto3";
package app;

import "extra.proto";
import "google/protobuf/empty.proto";

message Req {
  extra.Helper helper = 1;
  google.protobuf.Empty empty = 2;
}
`
	diags, err := sess.UpsertFile(context.Background(), "app.proto", []byte(doc))
	if err != nil {
		t.Fatalf("UpsertFile failed: %v", err)
	}
	if len(diags) != 0 {
		t.Fatalf("unexpected diagnostics: %+v", diags)
	}
	locs, ok := sess.DefinitionAt("app.proto", posOf(t, doc, "extra.Helper"))
	if !ok || len(locs) != 1 || locs[0].Path != "extra.proto" {
		t.Fatalf("DefinitionAt(extra.Helper) = %+v, %v", locs, ok)
	}
	files := sess.Files()
	if len(files) < 3 {
		t.Fatalf("expected at least 3 loaded files, got %v", files)
	}
}

func TestLSPSessionCustomOptionAndExtend(t *testing.T) {
	optsProto := `syntax = "proto3";
package custom;

import "google/protobuf/descriptor.proto";

extend google.protobuf.FieldOptions {
  // Marks a field as sensitive.
  bool sensitive = 50001;
}
`
	useProto := `syntax = "proto3";
package custom;

import "custom/opts.proto";

message Secret {
  string token = 1 [(custom.sensitive) = true];
}
`
	mem := protoc.MemResolver{
		"custom/opts.proto": []byte(optsProto),
		"custom/use.proto":  []byte(useProto),
	}

	sess, err := protoc.NewLSPSession(
		context.Background(),
		[]string{"custom/opts.proto", "custom/use.proto"},
		protoc.WithResolverOnly(mem),
		protoc.WithStandardImports(true),
	)
	if err != nil {
		t.Fatalf("NewLSPSession failed: %v", err)
	}

	// Definition on extend target google.protobuf.FieldOptions
	locs, ok := sess.DefinitionAt("custom/opts.proto", posOf(t, optsProto, "google.protobuf.FieldOptions"))
	if !ok || len(locs) != 1 || locs[0].Path != "google/protobuf/descriptor.proto" {
		t.Fatalf("DefinitionAt(FieldOptions) = %+v, %v", locs, ok)
	}

	// Definition & Hover on custom option reference (custom.sensitive)
	locs, ok = sess.DefinitionAt("custom/use.proto", posOf(t, useProto, "custom.sensitive"))
	if !ok || len(locs) != 1 || locs[0].Path != "custom/opts.proto" {
		t.Fatalf("DefinitionAt(custom.sensitive) = %+v, %v", locs, ok)
	}
	hov, ok := sess.HoverAt("custom/use.proto", posOf(t, useProto, "custom.sensitive"))
	if !ok || !strings.Contains(hov.Markdown, "Marks a field as sensitive.") {
		t.Fatalf("HoverAt(custom.sensitive) = %+v, %v", hov, ok)
	}
}

func TestLSPSessionLegacyDidChange(t *testing.T) {
	src := `syntax = "proto3";
package legacy;

message Item {
  string id = 1;
}
`
	sess, err := protoc.NewLSPSession(
		context.Background(),
		[]string{"item.proto"},
		protoc.WithResolverOnly(protoc.MemResolver{"item.proto": []byte(src)}),
	)
	if err != nil {
		t.Fatalf("NewLSPSession failed: %v", err)
	}
	updated := `syntax = "proto3";
package legacy;

message Item {
  string id = 1;
  int32 count = 2;
}
`
	diags, err := sess.DidChange("item.proto", []byte(updated), true)
	if err != nil {
		t.Fatalf("DidChange failed: %v", err)
	}
	if len(diags) != 0 {
		t.Fatalf("unexpected legacy diagnostics: %+v", diags)
	}
	hov, ok := sess.HoverAt("item.proto", posOf(t, updated, "count"))
	if !ok || !strings.Contains(hov.Markdown, "int32 legacy.Item.count = 2") {
		t.Fatalf("HoverAt(count) = %+v, %v", hov, ok)
	}
}

func TestLSPUTF16Positions(t *testing.T) {
	// Line 0: ASCII
	// Line 1: Cyrillic (2 UTF-8 bytes, 1 UTF-16 code unit per rune)
	// Line 2: Emoji 😀 (4 UTF-8 bytes, 2 UTF-16 code units) + ASCII
	src := []byte("abc\n// Привет\n// 😀 hi\n")

	// "hi" starts after "// 😀 " -> 3 ASCII (3) + 1 emoji (2) + 1 space (1) = UTF-16 char 6
	hiByte := uint32(strings.Index(string(src), "hi"))
	pos := protoc.ByteOffsetToPosition(src, hiByte)
	if pos.Line != 2 || pos.Character != 6 {
		t.Fatalf("ByteOffsetToPosition(hi) = %+v, want {2 6}", pos)
	}
	roundTrip := protoc.PositionToByteOffset(src, pos)
	if roundTrip != hiByte {
		t.Fatalf("PositionToByteOffset(%+v) = %d, want %d", pos, roundTrip, hiByte)
	}

	// Cyrillic "Привет" starts at "// " -> UTF-16 char 3, ends at char 9
	privByte := uint32(strings.Index(string(src), "Привет"))
	privPos := protoc.ByteOffsetToPosition(src, privByte)
	if privPos.Line != 1 || privPos.Character != 3 {
		t.Fatalf("ByteOffsetToPosition(Привет) = %+v, want {1 3}", privPos)
	}
	if got := protoc.PositionToByteOffset(src, privPos); got != privByte {
		t.Fatalf("round-trip Cyrillic offset = %d, want %d", got, privByte)
	}
}
