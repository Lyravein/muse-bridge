package tools

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRepairJSON_ControlCharsAndTrailingCommas(t *testing.T) {
	t.Run("raw control chars and trailing comma", func(t *testing.T) {
		raw := "<muse_tool_call>{\"name\":\"write_file\",\"arguments\":{\"path\":\"a.go\",\"content\":\"package main\nfunc main() {\n\tprintln(\\\"hi\\\")\n}\",}}</muse_tool_call>"
		calls, remaining, repaired, err := ParseAndRepair(raw, sampleTools(), ToolChoice{Mode: "auto"}, true)
		if err != nil {
			t.Fatalf("ParseAndRepair returned error: %v", err)
		}
		if !repaired {
			t.Fatal("repaired = false, want true for raw control chars plus trailing comma")
		}
		if remaining != "" {
			t.Fatalf("remainingText = %q, want empty", remaining)
		}
		if len(calls) != 1 || calls[0].Name != "write_file" {
			t.Fatalf("calls = %+v, want one write_file call", calls)
		}
		if !json.Valid([]byte(calls[0].Arguments)) {
			t.Fatalf("repaired arguments are not valid JSON: %q", calls[0].Arguments)
		}
		var args map[string]any
		if err := json.Unmarshal([]byte(calls[0].Arguments), &args); err != nil {
			t.Fatalf("unmarshal repaired arguments: %v", err)
		}
		content, _ := args["content"].(string)
		if !strings.Contains(content, "\nfunc main()") {
			t.Fatalf("content lost raw newlines: %q", content)
		}
		if !strings.Contains(content, "\tprintln(\"hi\")") {
			t.Fatalf("content lost raw tab or escaped quotes: %q", content)
		}
		if args["path"] != "a.go" {
			t.Fatalf("path = %v, want a.go", args["path"])
		}
	})

	t.Run("single quotes", func(t *testing.T) {
		raw := "<muse_tool_call>{'name':'read_file','arguments':{'path':'main.go'}}</muse_tool_call>"
		calls, _, repaired, err := ParseAndRepair(raw, sampleTools(), ToolChoice{Mode: "auto"}, true)
		if err != nil {
			t.Fatalf("ParseAndRepair returned error: %v", err)
		}
		if !repaired {
			t.Fatal("repaired = false, want true for single-quoted JSON")
		}
		if len(calls) != 1 || calls[0].Name != "read_file" {
			t.Fatalf("calls = %+v, want one read_file call", calls)
		}
		if !strings.Contains(calls[0].Arguments, `"path":"main.go"`) {
			t.Fatalf("arguments = %q, want normalized path", calls[0].Arguments)
		}
	})

	t.Run("double encoded arguments", func(t *testing.T) {
		raw := "<muse_tool_call>{\"name\":\"read_file\",\"arguments\":\"{\\\"path\\\":\\\"x.go\\\"}\"}</muse_tool_call>"
		calls, _, repaired, err := ParseAndRepair(raw, sampleTools(), ToolChoice{Mode: "auto"}, true)
		if err != nil {
			t.Fatalf("ParseAndRepair returned error: %v", err)
		}
		if !repaired {
			t.Fatal("repaired = false, want true for double-encoded arguments")
		}
		if len(calls) != 1 || !strings.Contains(calls[0].Arguments, `"path":"x.go"`) {
			t.Fatalf("double-encoded arguments were not unwrapped: %+v", calls)
		}
	})

	t.Run("alias normalization", func(t *testing.T) {
		raw := "<muse_tool_call>{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}</muse_tool_call>"
		calls, _, repaired, err := ParseAndRepair(raw, sampleTools(), ToolChoice{Mode: "auto"}, true)
		if err != nil {
			t.Fatalf("ParseAndRepair returned error: %v", err)
		}
		if !repaired || len(calls) != 1 || calls[0].Name != "terminal" {
			t.Fatalf("alias bash -> terminal not applied: %+v repaired=%v", calls, repaired)
		}
	})

	t.Run("numeric coercion", func(t *testing.T) {
		raw := "<muse_tool_call>{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\",\"limit\":\"42\"}}</muse_tool_call>"
		calls, _, repaired, err := ParseAndRepair(raw, sampleTools(), ToolChoice{Mode: "auto"}, true)
		if err != nil {
			t.Fatalf("ParseAndRepair returned error: %v", err)
		}
		if !repaired {
			t.Fatal("repaired = false, want true when a numeric string is coerced")
		}
		var args map[string]any
		if err := json.Unmarshal([]byte(calls[0].Arguments), &args); err != nil {
			t.Fatalf("unmarshal coerced arguments: %v", err)
		}
		if limit, ok := args["limit"].(float64); !ok || limit != 42 {
			t.Fatalf("limit = %#v, want numeric 42", args["limit"])
		}
	})

	t.Run("missing required field", func(t *testing.T) {
		raw := "<muse_tool_call>{\"name\":\"read_file\",\"arguments\":{\"limit\":3}}</muse_tool_call>"
		calls, _, _, err := ParseAndRepair(raw, sampleTools(), ToolChoice{Mode: "auto"}, true)
		if err == nil {
			t.Fatalf("expected required-field error, got calls %+v", calls)
		}
		if !strings.Contains(err.Error(), "path") {
			t.Fatalf("error %q must name the missing required property", err)
		}
	})
}

func TestParseAndRepair_NestedSchemaValidation(t *testing.T) {
	tools := []ToolDef{{
		Name: "spawn",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"meta": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"count": map[string]any{"type": "integer"},
					},
					"required": []string{"count"},
				},
			},
			"required": []string{"meta"},
		},
	}}
	good := `<muse_tool_call>{"name":"spawn","arguments":{"meta":{"count":"7"}}}</muse_tool_call>`
	calls, _, _, err := ParseAndRepair(good, tools, ToolChoice{Mode: "auto"}, true)
	if err != nil {
		t.Fatalf("nested coercion failed: %v", err)
	}
	if !strings.Contains(calls[0].Arguments, `"count":7`) {
		t.Fatalf("nested count was not coerced: %q", calls[0].Arguments)
	}

	bad := `<muse_tool_call>{"name":"spawn","arguments":{"meta":{}}}</muse_tool_call>`
	if _, _, _, err := ParseAndRepair(bad, tools, ToolChoice{Mode: "auto"}, true); err == nil {
		t.Fatal("expected nested required-field error for empty meta")
	}
}

func TestParseAndRepair_UnknownFencedJSONStaysProse(t *testing.T) {
	raw := "Here is a config:\n```json\n{\"theme\":\"dark\"}\n```"
	calls, remaining, _, err := ParseAndRepair(raw, sampleTools(), ToolChoice{Mode: "auto"}, true)
	if err != nil {
		t.Fatalf("ParseAndRepair returned error: %v", err)
	}
	if len(calls) != 0 {
		t.Fatalf("non-tool JSON fence was treated as a call: %+v", calls)
	}
	if !strings.Contains(remaining, "{\"theme\":\"dark\"}") {
		t.Fatalf("non-tool JSON fence was dropped from prose: %q", remaining)
	}
}

func TestParseAndRepair_FencedKnownToolFallsBack(t *testing.T) {
	raw := "I will read it.\n```json\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}\n```"
	calls, remaining, _, err := ParseAndRepair(raw, sampleTools(), ToolChoice{Mode: "auto"}, true)
	if err != nil {
		t.Fatalf("ParseAndRepair returned error: %v", err)
	}
	if len(calls) != 1 || calls[0].Name != "read_file" {
		t.Fatalf("fenced fallback did not produce a call: %+v", calls)
	}
	if strings.Contains(remaining, "```") {
		t.Fatalf("fenced tool block leaked into prose: %q", remaining)
	}
}

func TestParseAndRepair_UnterminatedBlockIsAnError(t *testing.T) {
	raw := "working <muse_tool_call>{\"name\":\"read_file\""
	calls, _, _, err := ParseAndRepair(raw, sampleTools(), ToolChoice{Mode: "auto"}, true)
	if err == nil {
		t.Fatalf("expected an unterminated block error, got calls %+v", calls)
	}
}

// Apostrophes inside a code payload must survive repair unchanged; only the
// surrounding JSON structure may be fixed.
func TestRepairJSON_DoesNotCorruptQuotedCode(t *testing.T) {
	code := "msg := \"it's ok\"\n\tfmt.Println(msg)"
	raw := "<muse_tool_call>{\"name\":\"write_file\",\"arguments\":{\"path\":\"b.go\",\"content\":\"msg := \\\"it's ok\\\"\n\tfmt.Println(msg)\",}}</muse_tool_call>"
	calls, _, repaired, err := ParseAndRepair(raw, sampleTools(), ToolChoice{Mode: "auto"}, true)
	if err != nil {
		t.Fatalf("ParseAndRepair returned error: %v", err)
	}
	if !repaired {
		t.Fatal("repaired = false, want true for raw newline plus trailing comma")
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(calls[0].Arguments), &args); err != nil {
		t.Fatalf("unmarshal repaired arguments: %v", err)
	}
	if got := args["content"]; got != code {
		t.Fatalf("content corrupted during repair:\n got %q\nwant %q", got, code)
	}
}

func TestRepairJSON_CarriageReturnAndTrailingCommaInArray(t *testing.T) {
	raw := "<muse_tool_call>{\"name\":\"read_file\",\"arguments\":{\"path\":\"c.go\",\"tags\":[\"a\",\"b\",],\"note\":\"x\ry\",}}</muse_tool_call>"
	calls, _, repaired, err := ParseAndRepair(raw, sampleTools(), ToolChoice{Mode: "auto"}, true)
	if err != nil {
		t.Fatalf("ParseAndRepair returned error: %v", err)
	}
	if !repaired {
		t.Fatal("repaired = false, want true for trailing array comma and raw CR")
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(calls[0].Arguments), &args); err != nil {
		t.Fatalf("unmarshal repaired arguments: %v", err)
	}
	if args["note"] != "x\ry" {
		t.Fatalf("note = %q, want raw CR preserved as an escaped character", args["note"])
	}
}
