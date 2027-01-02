package bisqpb

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// TestGoldenWireFormat proves these stubs read and write what the services used
// before: every case in testdata/golden.json has all fields set and was encoded
// by the hand-built descriptors (or the former dexUnifiedApi stubs) this package
// replaced. The JSON names the fields, so a wrong number, type or label fails.
func TestGoldenWireFormat(t *testing.T) {
	raw, err := os.ReadFile("testdata/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Message protoreflect.Name `json:"message"`
		From    string            `json:"from"`
		Wire    string            `json:"wire"`
		JSON    json.RawMessage   `json:"json"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(string(c.Message)+"/"+c.From, func(t *testing.T) {
			mt, err := protoregistry.GlobalTypes.FindMessageByName(File_bisqpb_bisq_proto.Package().Append(c.Message))
			if err != nil {
				t.Fatal(err)
			}
			fields := mt.New().Interface()
			if err := protojson.Unmarshal(c.JSON, fields); err != nil {
				t.Fatal(err)
			}
			encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			if got := hex.EncodeToString(encoded); got != c.Wire {
				t.Fatalf("encoded\n got %s\nwant %s", got, c.Wire)
			}

			// Fields a newer daemon adds must not break decoding.
			future := protowire.AppendString(protowire.AppendTag(encoded, 999, protowire.BytesType), "new")
			decoded := mt.New().Interface()
			if err := proto.Unmarshal(future, decoded); err != nil {
				t.Fatal(err)
			}
			if len(decoded.ProtoReflect().GetUnknown()) == 0 {
				t.Fatal("unknown field was dropped")
			}
			decoded.ProtoReflect().SetUnknown(nil)
			if !proto.Equal(decoded, fields) {
				t.Fatalf("decoded %v, want %v", decoded, fields)
			}
		})
	}
}
