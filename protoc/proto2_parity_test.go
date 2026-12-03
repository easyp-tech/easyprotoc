package protoc

import (
	"encoding/hex"
	"math"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
)

func TestProto2GroupsInMessageExtendAndOneof(t *testing.T) {
	t.Parallel()
	const src = `syntax = "proto2";
package p2;

message Target {
  extensions 100 to 200;
}

extend Target {
  optional group TopExtGroup = 100 [deprecated = true] {
    optional int32 a = 1;
    enum LocalEnum {
      ZERO = 0;
      ONE = 1;
    }
    optional LocalEnum e = 2 [default = ONE];
  }
}

message Outer {
  message Target {
    extensions 100 to 200;
  }
  message InnerType {}
  extend Target {
    optional InnerType inner_ext = 101;
    optional group NestedExtGroup = 102 {
      optional string s = 1;
    }
  }

  optional group MsgGroup = 1 [deprecated = true] {
    optional int32 x = 1;
    message Sub {
      optional int32 y = 1;
    }
    optional Sub sub = 2;
  }

  oneof choice {
    group OneofGroup = 2 {
      optional int32 z = 1;
    }
    string text = 3;
  }
}
`
	res, err := Compile(
		t.Context(),
		[]string{"groups.proto"},
		WithResolverOnly(MemResolver{"groups.proto": []byte(src)}),
		WithIncludeSourceInfo(true),
	)
	if err != nil {
		t.Fatalf("Compile failed: %v", err)
	}
	if _, err := res.Files(); err != nil {
		t.Fatalf("Result.Files() failed: %v", err)
	}

	fd := res.DescriptorSet().File[0]

	// Top-level messages: Target, TopExtGroup, Outer (in declaration order).
	if len(fd.MessageType) != 3 {
		t.Fatalf("top-level messages = %d, want 3", len(fd.MessageType))
	}
	if fd.MessageType[1].GetName() != "TopExtGroup" {
		t.Errorf("message[1] = %q, want TopExtGroup", fd.MessageType[1].GetName())
	}
	if len(fd.Extension) != 1 {
		t.Fatalf("top-level extensions = %d, want 1", len(fd.Extension))
	}
	topExt := fd.Extension[0]
	if topExt.GetType() != descriptorpb.FieldDescriptorProto_TYPE_GROUP {
		t.Errorf("topExt type = %v, want TYPE_GROUP", topExt.GetType())
	}
	if topExt.GetTypeName() != ".p2.TopExtGroup" {
		t.Errorf("topExt type_name = %q, want .p2.TopExtGroup", topExt.GetTypeName())
	}
	if !topExt.GetOptions().GetDeprecated() {
		t.Errorf("topExt deprecated = false, want true")
	}

	outer := fd.MessageType[2]
	if len(outer.Extension) != 2 {
		t.Fatalf("outer extensions = %d, want 2", len(outer.Extension))
	}
	if got := outer.Extension[0].GetExtendee(); got != ".p2.Outer.Target" {
		t.Errorf("nested extendee = %q, want .p2.Outer.Target", got)
	}
	if got := outer.Extension[0].GetTypeName(); got != ".p2.Outer.InnerType" {
		t.Errorf("nested ext type = %q, want .p2.Outer.InnerType", got)
	}
	if got := outer.Extension[1].GetTypeName(); got != ".p2.Outer.NestedExtGroup" {
		t.Errorf("nested group ext type = %q, want .p2.Outer.NestedExtGroup", got)
	}

	byField := map[string]*descriptorpb.FieldDescriptorProto{}
	for _, f := range outer.Field {
		byField[f.GetName()] = f
	}
	if got := byField["msggroup"].GetTypeName(); got != ".p2.Outer.MsgGroup" {
		t.Errorf("msggroup type_name = %q, want .p2.Outer.MsgGroup", got)
	}
	if !byField["msggroup"].GetOptions().GetDeprecated() {
		t.Errorf("msggroup deprecated = false, want true")
	}
	if got := byField["oneofgroup"].GetTypeName(); got != ".p2.Outer.OneofGroup" {
		t.Errorf("oneofgroup type_name = %q, want .p2.Outer.OneofGroup", got)
	}
	if byField["oneofgroup"].OneofIndex == nil || byField["oneofgroup"].GetOneofIndex() != 0 {
		t.Errorf("oneofgroup oneof_index = %v, want 0", byField["oneofgroup"].OneofIndex)
	}
	if fd.SourceCodeInfo == nil || len(fd.SourceCodeInfo.Location) == 0 {
		t.Errorf("expected non-empty SourceCodeInfo")
	}
}

func TestProto2MessageSetAnyGroupOptionsAndDefaults(t *testing.T) {
	t.Parallel()
	const src = `syntax = "proto2";
package opts;

import "google/protobuf/any.proto";
import "google/protobuf/descriptor.proto";

message MSet {
  option message_set_wire_format = true;
  extensions 4 to max;
}

message Elem {
  extend MSet {
    optional Elem ext = 1000;
  }
  optional string s = 1;
}

message Container {
  optional MSet mset = 1;
  optional google.protobuf.Any any = 2;
  optional group Grp = 3 {
    optional int32 v = 1;
  }
}

extend google.protobuf.MessageOptions {
  optional Container container = 50000;
  optional group TopGrp = 50001 {
    optional int32 x = 1;
  }
  optional float f_nan = 50002;
  optional double d_nan = 50003;
}

message Subject {
  option (container) = {
    mset {
      [opts.Elem.ext] { s: "hi" }
    }
    any {
      [type.googleapis.com/opts.Elem] { s: "any" }
    }
    Grp { v: 7 }
  };
  option (topgrp).x = 9;
  option (f_nan) = -nan;
  option (d_nan) = -nan;

  optional float large_f = 1 [default = 2e8];
  optional int32 __ = 2;
}
`
	res, err := Compile(
		t.Context(),
		[]string{"opts.proto"},
		WithResolverOnly(MemResolver{"opts.proto": []byte(src)}),
		WithStandardImports(true),
		WithIncludeSourceInfo(true),
	)
	if err != nil {
		t.Fatalf("Compile failed: %v", err)
	}

	fd := res.DescriptorSet().File[0]

	// MSet extension range max must be math.MaxInt32.
	mset := fd.MessageType[0]
	if got := mset.ExtensionRange[0].GetEnd(); got != math.MaxInt32 {
		t.Errorf("MSet max end = %d, want %d", got, math.MaxInt32)
	}

	if got := fd.MessageType[3].GetName(); got != "TopGrp" {
		t.Fatalf("message[3] = %q, want TopGrp", got)
	}
	subject := fd.MessageType[4]
	if got := subject.GetName(); got != "Subject" {
		t.Fatalf("message[4] = %q, want Subject", got)
	}
	if got := subject.Field[0].GetDefaultValue(); got != "2e+08" {
		t.Errorf("float default = %q, want 2e+08", got)
	}
	if subject.Field[1].JsonName == nil || subject.Field[1].GetJsonName() != "" {
		t.Errorf("field __ json_name = %v, want explicit empty string", subject.Field[1].JsonName)
	}

	raw, err := proto.Marshal(subject.Options)
	if err != nil {
		t.Fatal(err)
	}
	hexStr := hex.EncodeToString(raw)
	for _, sub := range []string{
		"0b10e8071a040a0268690c", // MSet Item group
		"747970652e676f6f676c65617069732e636f6d2f6f7074732e456c656d12050a03616e79", // Any type_url + value
		"1b08071c",               // Grp SGROUP/EGROUP
		"8bb51808098cb518",       // TopGrp extension SGROUP/EGROUP
		"95b5180000c07f",         // -nan float
		"99b518000000000000f87f", // -nan double
	} {
		if !containsHex(hexStr, sub) {
			t.Errorf("encoded options %s missing expected wire fragment %s", hexStr, sub)
		}
	}
}

func containsHex(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i += 2 {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}

func TestProto3OptionalLeadingUnderscoreOneofName(t *testing.T) {
	t.Parallel()
	const src = `syntax = "proto3";
package p3;
message M {
  optional int32 _foo = 1;
}
`
	res, err := Compile(t.Context(), []string{"opt.proto"}, WithResolverOnly(MemResolver{"opt.proto": []byte(src)}))
	if err != nil {
		t.Fatalf("Compile failed: %v", err)
	}
	msg := res.DescriptorSet().File[0].MessageType[0]
	if got := msg.OneofDecl[0].GetName(); got != "X_foo" {
		t.Errorf("synthetic oneof = %q, want X_foo", got)
	}
}
