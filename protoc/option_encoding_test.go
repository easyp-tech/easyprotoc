package protoc

import (
	"encoding/hex"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"
)

// The wanted bytes are what protoc 36.2 writes for the same sources.
func TestOptionValuesEncodeLikeProtoc(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		source string
		want   []string
	}{
		{
			name: "proto3 drops zeros without presence and packs scalars",
			source: `syntax = "proto3";
package p3;
import "google/protobuf/descriptor.proto";
enum Color { COLOR_UNSPECIFIED = 0; COLOR_RED = 1; }
message Flag {
  bool on = 1;
  string name = 2;
  int32 n = 3;
  Color color = 4;
  optional int32 opt = 5;
  oneof kind { int32 k = 6; string s = 7; }
  repeated int32 nums = 8;
  bytes raw = 9;
  double d = 10;
}
extend google.protobuf.EnumValueOptions { Flag flag = 50000; }
enum Feature {
  FEATURE_UNSPECIFIED = 0;
  FEATURE_A = 1 [(flag) = {on: false, name: "", n: 0, color: COLOR_UNSPECIFIED, opt: 0, k: 0, nums: [1, 2, 0], raw: "", d: 0}];
  FEATURE_B = 2 [(flag).on = false, (flag).name = "b"];
}`,
			want: []string{"82b51809280030004203010200", "82b51803120162"},
		},
		{
			name: "proto2 keeps zeros and packs only packed fields",
			source: `syntax = "proto2";
package p2;
import "google/protobuf/descriptor.proto";
message Flag { optional bool on = 1; optional string name = 2; repeated int32 nums = 3; repeated int32 packed = 4 [packed = true]; }
extend google.protobuf.EnumValueOptions { optional Flag flag = 50001; }
enum Feature { FEATURE_UNSPECIFIED = 0; FEATURE_A = 1 [(flag) = {on: false, name: "", nums: [1, 0], packed: [1, 0]}]; }`,
			want: []string{"8ab5180c080012001801180022020100"},
		},
		{
			name: "editions follow field_presence and repeated_field_encoding",
			source: `edition = "2023";
package ed;
import "google/protobuf/descriptor.proto";
message Flag { bool on = 1; bool imp = 2 [features.field_presence = IMPLICIT]; repeated int32 nums = 3; repeated int32 exp = 4 [features.repeated_field_encoding = EXPANDED]; }
extend google.protobuf.EnumValueOptions { Flag flag = 50002; }
enum Feature { FEATURE_UNSPECIFIED = 0; FEATURE_A = 1 [(flag) = {on: false, imp: false, nums: [1, 0], exp: [1, 0]}]; }`,
			want: []string{"92b5180a08001a02010020012000"},
		},
		{
			name: "repeated extensions pack and nested messages keep their rules",
			source: `syntax = "proto3";
package top;
import "google/protobuf/descriptor.proto";
message Inner { int32 a = 1; repeated int32 xs = 2; map<string, int32> m = 3; }
message Outer { Inner in = 1; repeated Inner ins = 2; bool b = 3; }
extend google.protobuf.EnumValueOptions {
  repeated int32 ints = 50010;
  int32 one = 50011;
  Outer outer = 50012;
}
enum Feature {
  FEATURE_UNSPECIFIED = 0;
  FEATURE_A = 1 [(ints) = 1, (ints) = 0, (one) = 0, (outer) = {in: {a: 0, xs: [0, 3]}, ins: [{a: 0}, {a: 2, m: [{key: "", value: 0}]}], b: false}];
}`,
			want: []string{"d2b518020100d8b51800e2b518120a04120200031200120808021a040a001000"},
		},
		{
			name: "proto2 extensions inside an option message pack when packed",
			source: `syntax = "proto2";
package n1;
import "google/protobuf/descriptor.proto";
message Box { extensions 100 to 199; }
extend Box { repeated int32 ext_packed = 101 [packed = true]; repeated int32 ext_plain = 102; }
extend google.protobuf.EnumValueOptions { optional Box box = 50020; }
enum Feature {
  FEATURE_UNSPECIFIED = 0;
  FEATURE_A = 1 [(box) = { [n1.ext_packed]: [1, 2, 0], [n1.ext_plain]: [1, 0] }];
  FEATURE_B = 2 [(box).(n1.ext_packed) = 1, (box).(n1.ext_packed) = 0];
}`,
			want: []string{"a2b6180caa0603010200b00601b00600", "a2b61805aa06020100"},
		},
		{
			name: "editions extensions inside an option message follow repeated_field_encoding",
			source: `edition = "2023";
package n2;
import "google/protobuf/descriptor.proto";
message Box { extensions 100 to 199; }
extend Box { repeated int32 ext_packed = 101; repeated int32 ext_expanded = 102 [features.repeated_field_encoding = EXPANDED]; }
extend google.protobuf.EnumValueOptions { Box box = 50021; }
enum Feature {
  FEATURE_UNSPECIFIED = 0;
  FEATURE_A = 1 [(box) = { [n2.ext_packed]: [1, 2, 0], [n2.ext_expanded]: [1, 0] }];
}`,
			want: []string{"aab6180caa0603010200b00601b00600"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result, err := Compile(t.Context(), []string{"options.proto"}, WithResolverOnly(MemResolver{"options.proto": []byte(tc.source)}), WithStandardImports(true))
			if err != nil {
				t.Fatal(err)
			}
			file := result.DescriptorSet().File[0]
			var got []string
			for _, value := range file.EnumType[len(file.EnumType)-1].Value {
				if value.Options == nil {
					continue
				}
				raw, err := proto.Marshal(value.Options)
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, hex.EncodeToString(raw))
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("options = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOptionLeadingDotImportedEnumEncodesLikeProtoc(t *testing.T) {
	t.Parallel()
	resolver := MemResolver{
		"other.proto": []byte(`syntax = "proto3";
package other;
enum Color { COLOR_UNSPECIFIED = 0; COLOR_RED = 1; }
`),
		"main.proto": []byte(`syntax = "proto3";
package main;
import "google/protobuf/descriptor.proto";
import "other.proto";
message Flag {
  .other.Color c = 1;
  repeated .other.Color cs = 2;
}
extend google.protobuf.EnumValueOptions {
  Flag flag = 50000;
  repeated .other.Color ext_cs = 50001;
}
enum Feature {
  FEATURE_UNSPECIFIED = 0;
  FEATURE_A = 1 [(flag) = {c: COLOR_UNSPECIFIED, cs: [COLOR_UNSPECIFIED, COLOR_RED]}, (ext_cs) = COLOR_UNSPECIFIED, (ext_cs) = COLOR_RED];
}
`),
	}
	result, err := Compile(t.Context(), []string{"main.proto"}, WithResolverOnly(resolver), WithStandardImports(true))
	if err != nil {
		t.Fatal(err)
	}
	file := result.DescriptorSet().File[0]
	raw, err := proto.Marshal(file.EnumType[0].Value[1].Options)
	if err != nil {
		t.Fatal(err)
	}
	// tag 50000: {2: [0, 1]} = 82 b5 18 04 12 02 00 01; tag 50001: [0, 1] = 8a b5 18 02 00 01
	const want = "82b51804120200018ab518020001"
	if got := hex.EncodeToString(raw); got != want {
		t.Errorf("options = %s, want %s", got, want)
	}
}
