// Command specgen writes spec/schema.json and docs/agent-spec.md from the
// spec package. Run from the repository root: go run ./spec/cmd/specgen
package main

import (
	"log"
	"os"

	"github.com/kimayatech/yaaf/spec"
)

func main() {
	schema, err := spec.GenerateSchema()
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile("spec/schema.json", schema, 0o644); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile("docs/agent-spec.md", spec.GenerateReference(), 0o644); err != nil {
		log.Fatal(err)
	}
}
