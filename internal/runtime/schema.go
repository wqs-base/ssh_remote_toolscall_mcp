package runtime

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"reflect"

	"ssh-remote-mcp/pkg/protocol"
)

// ValidateArgs validates a JSON argument object against a JSON Schema subset.
// Supported keywords: type, required, properties, additionalProperties,
// enum, minimum, maximum, minLength, maxLength, minItems, maxItems, items.
func ValidateArgs(schema json.RawMessage, args json.RawMessage) error {
	var schemaObj map[string]any
	if err := json.Unmarshal(schema, &schemaObj); err != nil {
		return protocol.NewAPIErrorf(protocol.CodeInternalError, "invalid tool input schema: %v", err)
	}
	if len(bytes.TrimSpace(args)) == 0 || string(bytes.TrimSpace(args)) == "null" {
		args = json.RawMessage(`{}`)
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "arguments is not valid JSON: %v", err)
	}
	if dec.More() {
		return protocol.NewAPIError(protocol.CodeInvalidArgument, "arguments contains trailing data")
	}
	if err := validateValue(schemaObj, value, ""); err != nil {
		return protocol.NewAPIError(protocol.CodeInvalidArgument, err.Error())
	}
	return nil
}

func validateValue(schema map[string]any, value any, path string) error {
	if typ, ok := schema["type"]; ok {
		if err := validateType(typ, value, path); err != nil {
			return err
		}
	}
	if enum, ok := schema["enum"].([]any); ok {
		found := false
		for _, e := range enum {
			if reflect.DeepEqual(e, value) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%s: value is not one of the allowed values", label(path))
		}
	}
	switch v := value.(type) {
	case string:
		if n, ok := schema["minLength"].(float64); ok && float64(len([]rune(v))) < n {
			return fmt.Errorf("%s: length must be at least %d", label(path), int(n))
		}
		if n, ok := schema["maxLength"].(float64); ok && float64(len([]rune(v))) > n {
			return fmt.Errorf("%s: length must be at most %d", label(path), int(n))
		}
	case json.Number:
		f, err := v.Float64()
		if err == nil {
			if n, ok := schema["minimum"].(float64); ok && f < n {
				return fmt.Errorf("%s: must be >= %v", label(path), n)
			}
			if n, ok := schema["maximum"].(float64); ok && f > n {
				return fmt.Errorf("%s: must be <= %v", label(path), n)
			}
		}
	case []any:
		if n, ok := schema["minItems"].(float64); ok && float64(len(v)) < n {
			return fmt.Errorf("%s: must contain at least %d items", label(path), int(n))
		}
		if n, ok := schema["maxItems"].(float64); ok && float64(len(v)) > n {
			return fmt.Errorf("%s: must contain at most %d items", label(path), int(n))
		}
		if items, ok := schema["items"].(map[string]any); ok {
			for i, item := range v {
				if err := validateValue(items, item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}
	case map[string]any:
		if req, ok := schema["required"].([]any); ok {
			for _, r := range req {
				name, _ := r.(string)
				if _, exists := v[name]; !exists {
					return fmt.Errorf("argument %q is required", joinPath(path, name))
				}
			}
		}
		props, _ := schema["properties"].(map[string]any)
		for key, val := range v {
			sub, known := props[key]
			if known {
				if subSchema, ok := sub.(map[string]any); ok {
					if err := validateValue(subSchema, val, joinPath(path, key)); err != nil {
						return err
					}
				}
				continue
			}
			if ap, ok := schema["additionalProperties"]; ok {
				switch allow := ap.(type) {
				case bool:
					if !allow {
						return fmt.Errorf("unknown argument %q", joinPath(path, key))
					}
				case map[string]any:
					if err := validateValue(allow, val, joinPath(path, key)); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func validateType(typ any, value any, path string) error {
	switch t := typ.(type) {
	case string:
		if !matchesType(t, value) {
			return fmt.Errorf("%s: must be of type %s", label(path), t)
		}
	case []any:
		for _, item := range t {
			if s, ok := item.(string); ok && matchesType(s, value) {
				return nil
			}
		}
		return fmt.Errorf("%s: has unexpected type", label(path))
	}
	return nil
}

func matchesType(t string, value any) bool {
	switch t {
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "string":
		_, ok := value.(string)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "null":
		return value == nil
	case "number":
		_, ok := value.(json.Number)
		return ok
	case "integer":
		n, ok := value.(json.Number)
		if !ok {
			return false
		}
		if i, err := n.Int64(); err == nil {
			_ = i
			return true
		}
		f, err := n.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return false
		}
		return f == math.Trunc(f)
	}
	return true
}

func label(path string) string {
	if path == "" {
		return "arguments"
	}
	return "argument " + path
}

func joinPath(base, key string) string {
	if base == "" {
		return key
	}
	return base + "." + key
}
