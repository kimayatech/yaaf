package spec

import (
	"bytes"
	"os"
	"reflect"
	"strings"
	"testing"
)

// The checked-in schema and reference must match the generator.
func TestGeneratedSpecFilesAreCurrent(t *testing.T) {
	schema, err := GenerateSchema()
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string][]byte{"schema.json": schema, "../docs/agent-spec.md": GenerateReference()} {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s is stale: run `go run ./spec/cmd/specgen` from the repository root", path)
		}
	}
}

// Every field of the spec has a description.
func TestEveryFieldIsDocumented(t *testing.T) {
	var walk func(reflect.Type, string)
	walk = func(t2 reflect.Type, path string) {
		for t2.Kind() == reflect.Pointer || t2.Kind() == reflect.Slice {
			t2 = t2.Elem()
		}
		if t2.Kind() != reflect.Struct {
			return
		}
		for i := 0; i < t2.NumField(); i++ {
			name, ok := jsonName(t2.Field(i))
			if !ok {
				continue
			}
			p := strings.TrimPrefix(path+"."+name, ".")
			if fieldDocs[p].Desc == "" {
				t.Errorf("agent spec field %s has no entry in fieldDocs", p)
			}
			walk(t2.Field(i).Type, p)
		}
	}
	walk(reflect.TypeOf(AgentSpec{}), "")
}
