package tools

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// aliasToCanonical maps common upstream tool spellings to a canonical name.
// An alias only applies when the canonical tool is actually offered by the
// client, so an alias can never invent a tool that was not declared.
var aliasToCanonical = map[string]string{
	"bash":             "terminal",
	"shell":            "terminal",
	"sh":               "terminal",
	"run":              "terminal",
	"exec":             "terminal",
	"execute":          "terminal",
	"run_command":      "terminal",
	"run_terminal_cmd": "terminal",
	"shell_command":    "terminal",
	"execute_command":  "terminal",
	"read":             "read_file",
	"readfile":         "read_file",
	"cat":              "read_file",
	"open_file":        "read_file",
	"view_file":        "read_file",
	"write":            "write_file",
	"writefile":        "write_file",
	"create_file":      "write_file",
	"save_file":        "write_file",
	"edit":             "apply_diff",
	"patch":            "apply_diff",
	"str_replace":      "apply_diff",
	"replace_in_file":  "apply_diff",
	"ls":               "list_dir",
	"list_dir":         "list_dir",
	"list_files":       "list_dir",
	"search":           "grep",
	"grep":             "grep",
	"websearch":        "web_search",
	"web_search":       "web_search",
}

// toolLookup indexes offered tools by lowercase name.
func toolLookup(tools []ToolDef) map[string]string {
	out := make(map[string]string, len(tools))
	for _, t := range tools {
		name := strings.TrimSpace(t.Name)
		if name == "" {
			continue
		}
		out[strings.ToLower(name)] = name
	}
	return out
}

// canonicalToolName resolves case and alias spellings to a declared tool name.
// Unknown names are returned trimmed and unchanged.
func canonicalToolName(name string, lookup map[string]string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	if canonical, ok := lookup[lower]; ok {
		return canonical
	}
	if target, ok := aliasToCanonical[lower]; ok {
		if canonical, ok := lookup[target]; ok {
			return canonical
		}
	}
	return trimmed
}

// schemaFor returns the parameter schema of a tool by canonical name.
func schemaFor(tools []ToolDef, name string) map[string]any {
	for _, t := range tools {
		if strings.EqualFold(t.Name, name) {
			return t.Parameters
		}
	}
	return nil
}

// coerceAndValidate rewrites primitive values to their declared JSON Schema
// types and enforces required properties recursively.
func coerceAndValidate(value any, schema map[string]any, path string) (any, bool, error) {
	if len(schema) == 0 {
		return value, false, nil
	}
	types := schemaTypes(schema)
	if len(types) == 0 {
		return value, false, nil
	}

	var lastErr error
	for _, t := range types {
		out, changed, err := coerceType(value, t, schema, path)
		if err == nil {
			return out, changed, nil
		}
		lastErr = err
	}
	return value, false, lastErr
}

func coerceType(value any, typ string, schema map[string]any, path string) (any, bool, error) {
	switch typ {
	case "object":
		return coerceObject(value, schema, path)
	case "array":
		return coerceArray(value, schema, path)
	case "integer":
		return coerceInteger(value, path)
	case "number":
		return coerceNumber(value, path)
	case "boolean":
		return coerceBoolean(value, path)
	case "string":
		return coerceString(value)
	default:
		return value, false, nil
	}
}

func coerceObject(value any, schema map[string]any, path string) (any, bool, error) {
	obj, ok := value.(map[string]any)
	if !ok {
		return nil, false, fmt.Errorf("tools: %s: expected object", displayPath(path))
	}
	changed := false
	props := schemaProperties(schema)
	for name, val := range obj {
		propSchema := props[name]
		if len(propSchema) == 0 {
			continue
		}
		out, ch, err := coerceAndValidate(val, propSchema, joinPath(path, name))
		if err != nil {
			return nil, false, err
		}
		if ch {
			obj[name] = out
			changed = true
		}
	}
	for _, name := range requiredNames(schema) {
		val, present := obj[name]
		if !present || val == nil {
			return nil, false, fmt.Errorf("tools: %s: missing required property %q", displayPath(path), name)
		}
	}
	return obj, changed, nil
}

func coerceArray(value any, schema map[string]any, path string) (any, bool, error) {
	items, ok := value.([]any)
	if !ok {
		return nil, false, fmt.Errorf("tools: %s: expected array", displayPath(path))
	}
	itemSchema, _ := schema["items"].(map[string]any)
	if len(itemSchema) == 0 {
		return items, false, nil
	}
	changed := false
	for i, item := range items {
		out, ch, err := coerceAndValidate(item, itemSchema, joinPath(path, strconv.Itoa(i)))
		if err != nil {
			return nil, false, err
		}
		if ch {
			items[i] = out
			changed = true
		}
	}
	return items, changed, nil
}

func coerceInteger(value any, path string) (any, bool, error) {
	switch v := value.(type) {
	case float64:
		if math.Trunc(v) == v {
			return v, false, nil
		}
		return nil, false, fmt.Errorf("tools: %s: expected integer", displayPath(path))
	case int:
		return float64(v), true, nil
	case int64:
		return float64(v), true, nil
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return nil, false, fmt.Errorf("tools: %s: expected integer", displayPath(path))
		}
		return float64(n), true, nil
	default:
		return nil, false, fmt.Errorf("tools: %s: expected integer", displayPath(path))
	}
}

func coerceNumber(value any, path string) (any, bool, error) {
	switch v := value.(type) {
	case float64:
		return v, false, nil
	case int:
		return float64(v), true, nil
	case string:
		n, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return nil, false, fmt.Errorf("tools: %s: expected number", displayPath(path))
		}
		return n, true, nil
	default:
		return nil, false, fmt.Errorf("tools: %s: expected number", displayPath(path))
	}
}

func coerceBoolean(value any, path string) (any, bool, error) {
	switch v := value.(type) {
	case bool:
		return v, false, nil
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "1", "yes":
			return true, true, nil
		case "false", "0", "no":
			return false, true, nil
		}
	}
	return nil, false, fmt.Errorf("tools: %s: expected boolean", displayPath(path))
}

func coerceString(value any) (any, bool, error) {
	switch v := value.(type) {
	case string:
		return v, false, nil
	case bool:
		return strconv.FormatBool(v), true, nil
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true, nil
	default:
		return value, false, nil
	}
}

func schemaTypes(schema map[string]any) []string {
	switch v := schema["type"].(type) {
	case string:
		if v == "" {
			return nil
		}
		return []string{v}
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func schemaProperties(schema map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	raw, ok := schema["properties"].(map[string]any)
	if !ok {
		return out
	}
	for name, val := range raw {
		if prop, ok := val.(map[string]any); ok {
			out[name] = prop
		}
	}
	return out
}

func requiredNames(schema map[string]any) []string {
	switch v := schema["required"].(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case string:
		if v == "" {
			return nil
		}
		return []string{v}
	default:
		return nil
	}
}

func joinPath(base, name string) string {
	if base == "" {
		return name
	}
	return base + "." + name
}

func displayPath(path string) string {
	if path == "" {
		return "arguments"
	}
	return path
}
