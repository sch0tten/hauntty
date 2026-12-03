package censustest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// SchemaCheck validates a decoded JSON value against the subset of JSON
// Schema the generated schemas use: type, properties, required, items,
// additionalProperties, enum, anyOf, $ref into $defs.
func SchemaCheck(root map[string]any, schema map[string]any, v any, path string) error {
	if ref, ok := schema["$ref"].(string); ok {
		def, ok := root["$defs"].(map[string]any)[strings.TrimPrefix(ref, "#/$defs/")].(map[string]any)
		if !ok {
			return fmt.Errorf("%s: unresolved %s", path, ref)
		}
		return SchemaCheck(root, def, v, path)
	}
	if alts, ok := schema["anyOf"].([]any); ok {
		var first error
		for _, s := range alts {
			err := SchemaCheck(root, s.(map[string]any), v, path)
			if err == nil {
				first = nil
				break
			}
			if first == nil {
				first = err
			}
		}
		if first != nil {
			return first
		}
	}
	if t, ok := schema["type"]; ok {
		types, _ := t.([]any)
		if s, ok := t.(string); ok {
			types = []any{s}
		}
		match := false
		for _, want := range types {
			switch want {
			case "object":
				_, ok := v.(map[string]any)
				match = match || ok
			case "array":
				_, ok := v.([]any)
				match = match || ok
			case "string":
				_, ok := v.(string)
				match = match || ok
			case "boolean":
				_, ok := v.(bool)
				match = match || ok
			case "integer":
				n, ok := v.(float64)
				match = match || ok && n == float64(int64(n))
			case "number":
				_, ok := v.(float64)
				match = match || ok
			case "null":
				match = match || v == nil
			}
		}
		if !match {
			return fmt.Errorf("%s: %T is not %v", path, v, t)
		}
	}
	if enum, ok := schema["enum"].([]any); ok {
		found := false
		for _, e := range enum {
			found = found || e == v
		}
		if !found {
			return fmt.Errorf("%s: %v is not one of %v", path, v, enum)
		}
	}
	switch val := v.(type) {
	case map[string]any:
		props, _ := schema["properties"].(map[string]any)
		for _, r := range asList(schema["required"]) {
			if _, ok := val[r.(string)]; !ok {
				return fmt.Errorf("%s: required property %q is missing", path, r)
			}
		}
		for k, item := range val {
			if p, ok := props[k].(map[string]any); ok {
				if err := SchemaCheck(root, p, item, path+"."+k); err != nil {
					return err
				}
				continue
			}
			switch ap := schema["additionalProperties"].(type) {
			case bool:
				if !ap || props != nil {
					// The schemas are generated from the marshalled types:
					// a property they do not describe is a drift.
					return fmt.Errorf("%s: property %q is not in the schema", path, k)
				}
			case map[string]any:
				if err := SchemaCheck(root, ap, item, path+"."+k); err != nil {
					return err
				}
			}
		}
	case []any:
		if items, ok := schema["items"].(map[string]any); ok {
			for i, item := range val {
				if err := SchemaCheck(root, items, item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

// ParseSchema is a published schema's text, decoded for SchemaCheck.
func ParseSchema(t testing.TB, text string) map[string]any {
	t.Helper()
	var s map[string]any
	if err := json.Unmarshal([]byte(text), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// ValidateJSON marshals v as the client prints it and checks it against
// schema; what names it in the failure.
func ValidateJSON(t testing.TB, schema map[string]any, v any, what string) {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	var decoded any
	if err := json.Unmarshal(bytes.TrimRight(b.Bytes(), "\n"), &decoded); err != nil {
		t.Fatal(err)
	}
	if err := SchemaCheck(schema, schema, decoded, "$"); err != nil {
		t.Errorf("%s does not validate against its schema: %v", what, err)
	}
}
