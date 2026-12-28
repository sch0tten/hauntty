package cli

import (
	"path/filepath"
	"testing"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/census/censustest"
)

// The contract document is generated from the registry, and the checked-in
// copy is that text.
func TestContractDocIsCurrent(t *testing.T) {
	censustest.GoldenFile(t, filepath.Join("..", "..", "docs", "census-contract.md"), census.ContractDoc(thisContract()))
}

// The exec schema is generated, and the checked-in copy is current.
func TestSchemasOfExecAreCurrent(t *testing.T) {
	text, err := schemaText("exec")
	if err != nil {
		t.Fatal(err)
	}
	censustest.GoldenFile(t, filepath.Join("..", "..", "docs", "schema", "exec-v1.schema.json"), text)
	text, err = schemaText("ensure")
	if err != nil {
		t.Fatal(err)
	}
	censustest.GoldenFile(t, filepath.Join("..", "..", "docs", "schema", "ensure-v1.schema.json"), text)
	if _, err := schemaText("tree"); err == nil {
		t.Error("--schema tree must be refused")
	}
}
