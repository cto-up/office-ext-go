// Package contracttest holds the kit's messages to contract/v1/openapi.yaml.
package contracttest

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"
)

// Contract is the file, to check messages with.
type Contract struct {
	Doc      map[string]any
	compiler *jsonschema.Compiler
}

// Load reads the file.
func Load(t testing.TB) *Contract {
	t.Helper()
	_, here, _, _ := runtime.Caller(0)
	file, err := os.ReadFile(filepath.Join(filepath.Dir(here), "../../contract/v1/openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc any
	if err := yaml.Unmarshal(file, &doc); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft4)
	c.AssertFormat()
	if err := c.AddResource("file:///openapi.json", parsed); err != nil {
		t.Fatal(err)
	}
	return &Contract{Doc: parsed.(map[string]any), compiler: c}
}

// At is what the keys lead to, nil when there is nothing.
func (c *Contract) At(keys ...string) any {
	var v any = c.Doc
	for _, k := range keys {
		m, _ := v.(map[string]any)
		v = m[k]
	}
	return v
}

// Check says why body is not the schema at pointer, such as
// #/components/schemas/Event.
func (c *Contract) Check(pointer string, body []byte) error {
	s, err := c.compiler.Compile("file:///openapi.json" + pointer)
	if err != nil {
		return err
	}
	v, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
	if err != nil {
		return err
	}
	return s.Validate(v)
}
