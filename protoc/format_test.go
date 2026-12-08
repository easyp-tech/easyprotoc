package protoc_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/easyp-tech/easyprotoc/protoc"
)

func TestFormatPreservesCommentsAndIsIdempotent(t *testing.T) {
	input := `syntax="proto3";
package   acme.user.v1;

import public  "google/protobuf/timestamp.proto" ;

option go_package="example.com/acme/user/v1;userv1";

// Leading comment for User.
message   User{
  // Field doc
  string   id=1 [deprecated=true,json_name="userId"]; // trailing comment
  map< string , .acme.user.v1.Meta >   tags = 2;
  int32 offset = 3 [default = -1];

  /* Block comment
   * kept intact */
  message Empty   {   }
  message Meta {
    string key = 1;
  }
}

service   UserService  {
  rpc   GetUser ( User )   returns ( User ) {
    option (google.api.http) = {
      get: "/v1/users/{id}"
      body: "*"
    };
  }
  rpc Ping(User) returns (User) {}
}
`

	got, err := protoc.Format([]byte(input), protoc.FormatOptions{IndentSize: 2})
	if err != nil {
		t.Fatalf("Format failed: %v", err)
	}
	s := string(got)

	for _, want := range []string{
		`syntax = "proto3";`,
		`package acme.user.v1;`,
		`import public "google/protobuf/timestamp.proto";`,
		`option go_package = "example.com/acme/user/v1;userv1";`,
		`// Leading comment for User.`,
		"message User {",
		`  string id = 1 [deprecated = true, json_name = "userId"]; // trailing comment`,
		`  map<string, .acme.user.v1.Meta> tags = 2;`,
		`  int32 offset = 3 [default = -1];`,
		`  message Empty {}`,
		`  rpc GetUser(User) returns (User) {`,
		`    option (google.api.http) = {`,
		`      get: "/v1/users/{id}"`,
		`      body: "*"`,
		`    };`,
		`  rpc Ping(User) returns (User) {}`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("expected formatted output to contain %q\nfull output:\n%s", want, s)
		}
	}

	// Idempotency: Format(Format(x)) == Format(x)
	second, err := protoc.Format(got, protoc.FormatOptions{IndentSize: 2})
	if err != nil {
		t.Fatalf("second Format failed: %v", err)
	}
	if !bytes.Equal(got, second) {
		t.Fatalf("Format is not idempotent!\n--- first ---\n%s\n--- second ---\n%s", string(got), string(second))
	}
}

func TestFormatRejectsSyntaxError(t *testing.T) {
	broken := `syntax = "proto3";
message Broken {
  string x =
}
`
	if _, err := protoc.Format([]byte(broken), protoc.FormatOptions{}); err == nil {
		t.Fatalf("expected Format to reject syntactically broken file")
	}
}
