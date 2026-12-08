package protoc_test

import (
	"context"
	"strings"
	"testing"

	"github.com/easyp-tech/easyprotoc/protoc"
)

func TestLSPSessionLazyEnsureFilesLoaded(t *testing.T) {
	typesProto := `syntax = "proto3";
package acme.common;

message Address {
  string city = 1;
}
`
	userProto := `syntax = "proto3";
package acme.user;

import "acme/common/types.proto";

message User {
  acme.common.Address home = 1;
}
`
	orderProto := `syntax = "proto3";
package acme.order;

import "acme/common/types.proto";

message Order {
  acme.common.Address shipping = 1;
}
`
	mem := protoc.MemResolver{
		"acme/common/types.proto": []byte(typesProto),
		"acme/user/user.proto":    []byte(userProto),
		"acme/order/order.proto":  []byte(orderProto),
	}

	// Start with an empty session (lazy initialization).
	sess, err := protoc.NewLSPSession(
		context.Background(),
		nil,
		protoc.WithResolverOnly(mem),
		protoc.WithStandardImports(true),
	)
	if err != nil {
		t.Fatalf("NewLSPSession(nil): %v", err)
	}
	if sess.HasFile("acme/user/user.proto") {
		t.Fatalf("expected user.proto not loaded initially")
	}

	// Load only user.proto via UpsertFile -> transitively loads types.proto, NOT order.proto.
	diags, err := sess.UpsertFile(context.Background(), "acme/user/user.proto", []byte(userProto))
	if err != nil || len(diags) != 0 {
		t.Fatalf("UpsertFile(user.proto): diags=%+v err=%v", diags, err)
	}
	if !sess.HasFile("acme/common/types.proto") {
		t.Fatalf("expected transitive import types.proto to be loaded")
	}
	if sess.HasFile("acme/order/order.proto") {
		t.Fatalf("order.proto should remain unloaded until demanded")
	}

	// Demand-load order.proto via EnsureFilesLoaded.
	if err := sess.EnsureFilesLoaded(context.Background(), []string{"acme/order/order.proto", "acme/user/user.proto"}); err != nil {
		t.Fatalf("EnsureFilesLoaded: %v", err)
	}
	if !sess.HasFile("acme/order/order.proto") {
		t.Fatalf("expected order.proto loaded after EnsureFilesLoaded")
	}

	// ReferencesAt on Address now finds declarations + both user.proto and order.proto!
	locs, ok := sess.ReferencesAt("acme/user/user.proto", posOf(t, userProto, "acme.common.Address"), true)
	if !ok || len(locs) != 3 {
		t.Fatalf("expected 3 references (decl + user + order), got %d: %+v", len(locs), locs)
	}
}

func TestLSPSessionCompletionContexts(t *testing.T) {
	commonProto := `syntax = "proto3";
package acme.common;

import "google/protobuf/descriptor.proto";

// Shared postal address.
message Address {
  string city = 1;
}

enum Status {
  STATUS_UNSPECIFIED = 0;
}

extend google.protobuf.FieldOptions {
  bool sensitive = 50001;
}
`
	userProto := `syntax = "proto3";
package acme.user;

import "acme/common/types.proto";

message User {
  reserved 2, 19000 to 19999;
  string id = 1;
}

service UserService {
  rpc GetUser(User) returns (User);
}
`
	mem := protoc.MemResolver{
		"acme/common/types.proto": []byte(commonProto),
		"acme/user/user.proto":    []byte(userProto),
	}
	sess, err := protoc.NewLSPSession(
		context.Background(),
		[]string{"acme/user/user.proto", "acme/common/types.proto"},
		protoc.WithResolverOnly(mem),
		protoc.WithStandardImports(true),
	)
	if err != nil {
		t.Fatalf("NewLSPSession: %v", err)
	}

	hasLabel := func(items []protoc.LSPCompletionItem, want string) bool {
		for _, it := range items {
			if it.Label == want {
				return true
			}
		}
		return false
	}

	// 1. Import path completion (including WKT + extra workspace paths)
	impEdit := strings.Replace(userProto, `import "acme/common/types.proto";`, `import "google/protobuf/time`, 1)
	_, _ = sess.UpsertFile(context.Background(), "acme/user/user.proto", []byte(impEdit))
	pos := protoc.ByteOffsetToPosition([]byte(impEdit), uint32(strings.Index(impEdit, `time`)+len("time")))
	items := sess.CompleteAt("acme/user/user.proto", pos, []string{"acme/extra/billing.proto"})
	if !hasLabel(items, "google/protobuf/timestamp.proto") {
		t.Fatalf("expected timestamp.proto in import completions, got %+v", items)
	}

	// 2. Field tag number completion skips reserved 2 -> suggests 3!
	tagEdit := strings.Replace(userProto, "string id = 1;", "string id = 1;\n  string email = ", 1)
	_, _ = sess.UpsertFile(context.Background(), "acme/user/user.proto", []byte(tagEdit))
	tagOff := uint32(strings.Index(tagEdit, "string email = ") + len("string email = "))
	items = sess.CompleteAt("acme/user/user.proto", protoc.ByteOffsetToPosition([]byte(tagEdit), tagOff), nil)
	if len(items) == 0 || items[0].Label != "3" || items[0].InsertText != "3;" {
		t.Fatalf("expected next tag '3;', got %+v", items)
	}

	// 3. Qualified type completion (acme.common.| -> Address, Status with doc comment)
	typeEdit := strings.Replace(userProto, "string id = 1;", "string id = 1;\n  acme.common.", 1)
	_, _ = sess.UpsertFile(context.Background(), "acme/user/user.proto", []byte(typeEdit))
	typeOff := uint32(strings.Index(typeEdit, "acme.common.") + len("acme.common."))
	items = sess.CompleteAt("acme/user/user.proto", protoc.ByteOffsetToPosition([]byte(typeEdit), typeOff), nil)
	var foundAddr bool
	for _, it := range items {
		if it.Label == "acme.common.Address" && it.InsertText == "Address" && strings.Contains(it.Documentation, "Shared postal address.") {
			foundAddr = true
		}
	}
	if !foundAddr {
		t.Fatalf("expected Address completion with doc comment, got %+v", items)
	}

	// 4. Field option completion inside [...] offers built-in deprecated AND custom (acme.common.sensitive)
	optEdit := strings.Replace(userProto, "string id = 1;", "string id = 1 [", 1)
	_, _ = sess.UpsertFile(context.Background(), "acme/user/user.proto", []byte(optEdit))
	optOff := uint32(strings.Index(optEdit, "string id = 1 [") + len("string id = 1 ["))
	items = sess.CompleteAt("acme/user/user.proto", protoc.ByteOffsetToPosition([]byte(optEdit), optOff), nil)
	if !hasLabel(items, "deprecated") || !hasLabel(items, "(acme.common.sensitive)") {
		t.Fatalf("expected deprecated and (acme.common.sensitive) in option completions, got %+v", items)
	}

	// 5. RPC input completion suggests messages (User, Address) + stream, NOT enum Status
	rpcEdit := strings.Replace(userProto, "rpc GetUser(User) returns (User);", "rpc GetUser(", 1)
	_, _ = sess.UpsertFile(context.Background(), "acme/user/user.proto", []byte(rpcEdit))
	rpcOff := uint32(strings.Index(rpcEdit, "rpc GetUser(") + len("rpc GetUser("))
	items = sess.CompleteAt("acme/user/user.proto", protoc.ByteOffsetToPosition([]byte(rpcEdit), rpcOff), nil)
	if !hasLabel(items, "User") || !hasLabel(items, "stream") || hasLabel(items, "acme.common.Status") {
		t.Fatalf("unexpected RPC completions: %+v", items)
	}
}

func TestLSPSessionReferencesAndQualifierPreservingRename(t *testing.T) {
	commonProto := `syntax = "proto3";
package acme.common;

message Address {
  message Zip {
    string code = 1;
  }
  string city = 1;
}
`
	userProto := `syntax = "proto3";
package acme.user;

import "acme/common/types.proto";

message User {
  acme.common.Address primary = 1;
  map<string, .acme.common.Address> others = 2;
  acme.common.Address.Zip zip = 3;
}

service UserService {
  rpc UpdateAddress(acme.common.Address) returns (User);
}
`
	mem := protoc.MemResolver{
		"acme/common/types.proto": []byte(commonProto),
		"acme/user/user.proto":    []byte(userProto),
	}
	sess, err := protoc.NewLSPSession(
		context.Background(),
		[]string{"acme/common/types.proto", "acme/user/user.proto"},
		protoc.WithResolverOnly(mem),
	)
	if err != nil {
		t.Fatalf("NewLSPSession: %v", err)
	}

	// PrepareRename on qualified reference returns only "Address" range & defining file.
	addrPos := posOf(t, userProto, "acme.common.Address primary")
	rng, placeholder, defPath, ok := sess.PrepareRenameAt("acme/user/user.proto", addrPos)
	if !ok || placeholder != "Address" || defPath != "acme/common/types.proto" {
		t.Fatalf("PrepareRenameAt = (%+v, %q, %q, %v)", rng, placeholder, defPath, ok)
	}
	if rng.End.Character-rng.Start.Character != len("Address") {
		t.Fatalf("PrepareRenameAt range should cover only 'Address', got %+v", rng)
	}

	// Rename Address -> PostalAddress across both files, preserving qualifiers and updating Address.Zip!
	edits, err := sess.RenameAt("acme/user/user.proto", addrPos, "PostalAddress")
	if err != nil {
		t.Fatalf("RenameAt: %v", err)
	}
	if len(edits["acme/common/types.proto"]) != 1 {
		t.Fatalf("expected 1 edit in types.proto, got %+v", edits["acme/common/types.proto"])
	}
	if len(edits["acme/user/user.proto"]) != 4 {
		t.Fatalf("expected 4 edits in user.proto (field, map value, nested prefix, rpc), got %d: %+v", len(edits["acme/user/user.proto"]), edits["acme/user/user.proto"])
	}

	// Apply edits to userProto in reverse order and verify qualifiers are preserved!
	updatedUser := applyTestEdits(userProto, edits["acme/user/user.proto"])
	for _, want := range []string{
		"acme.common.PostalAddress primary = 1;",
		"map<string, .acme.common.PostalAddress> others = 2;",
		"acme.common.PostalAddress.Zip zip = 3;",
		"rpc UpdateAddress(acme.common.PostalAddress) returns (User);",
	} {
		if !strings.Contains(updatedUser, want) {
			t.Fatalf("expected %q in renamed output:\n%s", want, updatedUser)
		}
	}

	// Invalid identifier rejected
	if _, err := sess.RenameAt("acme/user/user.proto", addrPos, "123Bad"); err == nil {
		t.Fatalf("expected error on invalid protobuf identifier")
	}
}

func TestLSPSessionSemanticTokens(t *testing.T) {
	src := `syntax = "proto3";
package acme.demo;

import "google/protobuf/timestamp.proto";

/* Multi-line
 * block comment */
message Item {
  // Keyword-named field must still classify as property, not keyword.
  string message = 1 [deprecated = true];
  google.protobuf.Timestamp created_at = 2;
}
`
	sess, err := protoc.NewLSPSession(
		context.Background(),
		[]string{"demo.proto"},
		protoc.WithResolverOnly(protoc.MemResolver{"demo.proto": []byte(src)}),
		protoc.WithStandardImports(true),
	)
	if err != nil {
		t.Fatalf("NewLSPSession: %v", err)
	}

	data := sess.SemanticTokens("demo.proto")
	if len(data) == 0 || len(data)%5 != 0 {
		t.Fatalf("invalid semantic tokens length: %d", len(data))
	}

	types := protoc.LSPSemanticTokenTypes()
	mods := protoc.LSPSemanticTokenModifiers()

	type decodedTok struct {
		line, char, length int
		typ                string
		modBits            uint32
	}
	var toks []decodedTok
	line, char := 0, 0
	for i := 0; i < len(data); i += 5 {
		dLine, dChar, l, tIdx, mBits := int(data[i]), int(data[i+1]), int(data[i+2]), int(data[i+3]), data[i+4]
		line += dLine
		if dLine > 0 {
			char = dChar
		} else {
			char += dChar
		}
		toks = append(toks, decodedTok{line: line, char: char, length: l, typ: types[tIdx], modBits: mBits})
	}

	// Verify field named "message" on line 9 is classified as property + deprecated!
	deprecatedBit := uint32(0)
	defaultLibBit := uint32(0)
	for i, m := range mods {
		if m == "deprecated" {
			deprecatedBit = 1 << uint(i)
		}
		if m == "defaultLibrary" {
			defaultLibBit = 1 << uint(i)
		}
	}

	var foundMsgField, foundTimestamp, foundBlockLine2 bool
	for _, tk := range toks {
		if tk.line == 9 && tk.length == len("message") && tk.typ == "property" && (tk.modBits&deprecatedBit) != 0 {
			foundMsgField = true
		}
		if tk.line == 10 && tk.length == len("Timestamp") && tk.typ == "struct" && (tk.modBits&defaultLibBit) != 0 {
			foundTimestamp = true
		}
		if tk.line == 6 && tk.typ == "comment" {
			foundBlockLine2 = true
		}
	}
	if !foundMsgField {
		t.Fatalf("field named 'message' was not classified as deprecated property: %+v", toks)
	}
	if !foundTimestamp {
		t.Fatalf("Timestamp was not classified as defaultLibrary struct: %+v", toks)
	}
	if !foundBlockLine2 {
		t.Fatalf("second line of multiline block comment missing: %+v", toks)
	}
}

func applyTestEdits(src string, edits []protoc.LSPTextEdit) string {
	b := []byte(src)
	for i := len(edits) - 1; i >= 0; i-- {
		e := edits[i]
		start := int(protoc.PositionToByteOffset(b, e.Range.Start))
		end := int(protoc.PositionToByteOffset(b, e.Range.End))
		out := make([]byte, 0, start+len(e.NewText)+(len(b)-end))
		out = append(out, b[:start]...)
		out = append(out, e.NewText...)
		out = append(out, b[end:]...)
		b = out
	}
	return string(b)
}
