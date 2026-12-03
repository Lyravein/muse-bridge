package tools

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Open/close markers for the bridge convention. The <tool_call> pair is a
// fallback for models that ignore the preferred tag name.
const (
	openMuseTag   = "<muse_tool_call>"
	closeMuseTag  = "</muse_tool_call>"
	openPlainTag  = "<tool_call>"
	closePlainTag = "</tool_call>"
)

// ParseAndRepair extracts tool calls from assistant text, repairs common JSON
// defects, normalizes aliases, coerces parameters against the declared schema,
// and enforces tool_choice and parallel_tool_calls policy.
func ParseAndRepair(text string, tools []ToolDef, choice ToolChoice, parallel bool) ([]ToolCall, string, bool, error) {
	lookup := toolLookup(tools)
	blocks, remaining, dangling := extractBlocks(text)
	repaired := false

	if len(blocks) == 0 && dangling {
		return nil, remaining, false, fmt.Errorf("tools: unterminated tool call block")
	}

	var calls []ToolCall
	for _, block := range blocks {
		parsed, blockRepaired, err := parseBlock(block, tools, lookup)
		if blockRepaired {
			repaired = true
		}
		if err != nil {
			return calls, remaining, repaired, err
		}
		calls = append(calls, parsed...)
	}

	if len(blocks) == 0 {
		fenced, fencedRemaining, fencedRepaired := extractFencedTools(text, tools, lookup)
		if len(fenced) > 0 {
			calls = fenced
			remaining = fencedRemaining
			repaired = repaired || fencedRepaired
		}
	}

	assignCallIDs(calls)

	normalized := normalizeChoice(choice)
	if normalized.Mode == ChoiceNone {
		if err := ValidatePolicy(calls, remaining, normalized, parallel); err != nil {
			return nil, remaining, repaired, err
		}
		return nil, remaining, repaired, nil
	}
	if err := ValidatePolicy(calls, remaining, normalized, parallel); err != nil {
		return calls, remaining, repaired, err
	}
	return calls, remaining, repaired, nil
}

// extractBlocks removes every tagged tool block and returns the bodies plus the
// text that remains as prose. dangling reports an unterminated opening tag.
func extractBlocks(text string) ([]string, string, bool) {
	var blocks []string
	var b strings.Builder
	dangling := false
	i := 0
	for i < len(text) {
		idx, length, closer := nextOpenTag(text, i)
		if idx < 0 {
			b.WriteString(text[i:])
			break
		}
		b.WriteString(text[i:idx])
		bodyStart := idx + length
		closeIdx := strings.Index(text[bodyStart:], closer)
		if closeIdx < 0 {
			// Unterminated tag: keep the remainder as prose so the parse
			// failure is visible instead of silently dropping user text.
			b.WriteString(text[idx:])
			dangling = true
			break
		}
		blocks = append(blocks, text[bodyStart:bodyStart+closeIdx])
		i = bodyStart + closeIdx + len(closer)
	}
	return blocks, strings.TrimSpace(b.String()), dangling
}

func nextOpenTag(text string, from int) (idx int, length int, closer string) {
	muse := strings.Index(text[from:], openMuseTag)
	plain := strings.Index(text[from:], openPlainTag)
	switch {
	case muse < 0 && plain < 0:
		return -1, 0, ""
	case muse >= 0 && (plain < 0 || muse <= plain):
		return from + muse, len(openMuseTag), closeMuseTag
	default:
		return from + plain, len(openPlainTag), closePlainTag
	}
}

// parseBlock decodes one block body into zero or more normalized calls.
func parseBlock(body string, tools []ToolDef, lookup map[string]string) ([]ToolCall, bool, error) {
	repairedJSON, repaired := repairJSONBody(body)
	if !json.Valid([]byte(repairedJSON)) {
		return nil, repaired, fmt.Errorf("tools: unparseable tool call JSON: %s", truncate(repairedJSON, 160))
	}
	var doc any
	if err := json.Unmarshal([]byte(repairedJSON), &doc); err != nil {
		return nil, repaired, fmt.Errorf("tools: decode tool call: %w", err)
	}

	documents := flattenDocuments(doc)
	out := make([]ToolCall, 0, len(documents))
	for _, item := range documents {
		call, callRepaired, err := buildCall(item, tools, lookup)
		if err != nil {
			return nil, repaired || callRepaired, err
		}
		out = append(out, call)
		repaired = repaired || callRepaired
	}
	return out, repaired, nil
}

func flattenDocuments(doc any) []map[string]any {
	switch v := doc.(type) {
	case map[string]any:
		return []map[string]any{v}
	case []any:
		out := make([]map[string]any, 0, len(v))
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	default:
		return nil
	}
}

func buildCall(item map[string]any, tools []ToolDef, lookup map[string]string) (ToolCall, bool, error) {
	repaired := false
	name, rawArgs := splitCallFields(item)

	canonical := canonicalToolName(name, lookup)
	if canonical != name && canonical != "" {
		repaired = true
	}
	if canonical == "" {
		return ToolCall{}, repaired, fmt.Errorf("tools: tool call missing name")
	}

	argsMap, argsRepaired, err := normalizeArguments(rawArgs)
	if err != nil {
		return ToolCall{}, repaired || argsRepaired, err
	}
	repaired = repaired || argsRepaired

	if schema := schemaFor(tools, canonical); len(schema) > 0 {
		coerced, changed, err := coerceAndValidate(argsMap, schema, "")
		if err != nil {
			return ToolCall{}, repaired, fmt.Errorf("%s: %w", canonical, err)
		}
		if obj, ok := coerced.(map[string]any); ok {
			argsMap = obj
		}
		repaired = repaired || changed
	}

	encoded, err := json.Marshal(argsMap)
	if err != nil {
		return ToolCall{}, repaired, fmt.Errorf("tools: encode normalized arguments: %w", err)
	}
	id, _ := item["id"].(string)
	return ToolCall{ID: strings.TrimSpace(id), Name: canonical, Arguments: string(encoded)}, repaired, nil
}

func splitCallFields(item map[string]any) (string, any) {
	name, _ := item["name"].(string)
	rawArgs, hasArgs := item["arguments"]
	if fn, ok := item["function"].(map[string]any); ok {
		if name == "" {
			name, _ = fn["name"].(string)
		}
		if !hasArgs {
			rawArgs, hasArgs = fn["arguments"]
		}
	}
	if !hasArgs {
		for _, key := range []string{"parameters", "args", "input"} {
			if v, ok := item[key]; ok {
				rawArgs = v
				hasArgs = true
				break
			}
		}
	}
	if !hasArgs {
		rawArgs = map[string]any{}
	}
	return strings.TrimSpace(name), rawArgs
}

// normalizeArguments unwraps a double-encoded arguments string into an object.
func normalizeArguments(raw any) (map[string]any, bool, error) {
	switch v := raw.(type) {
	case map[string]any:
		return v, false, nil
	case nil:
		return map[string]any{}, false, nil
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" || trimmed == "null" {
			return map[string]any{}, false, nil
		}
		repairedJSON, repaired := repairJSONBody(trimmed)
		var doc any
		if err := json.Unmarshal([]byte(repairedJSON), &doc); err != nil {
			return nil, repaired, fmt.Errorf("tools: decode string arguments: %w", err)
		}
		if obj, ok := doc.(map[string]any); ok {
			return obj, true, nil
		}
		return map[string]any{"input": doc}, true, nil
	default:
		return map[string]any{"input": v}, true, nil
	}
}

func assignCallIDs(calls []ToolCall) {
	for i := range calls {
		if calls[i].ID == "" {
			calls[i].ID = fmt.Sprintf("call_%d", i+1)
		}
	}
}

// extractFencedTools is the fallback path: a ```json fence whose decoded object
// names a declared tool is treated as a call, so clients that never emit the
// tag still work. Fences naming unknown JSON stay in the prose.
func extractFencedTools(text string, tools []ToolDef, lookup map[string]string) ([]ToolCall, string, bool) {
	var calls []ToolCall
	var b strings.Builder
	remaining := text
	repaired := false

	for {
		start := strings.Index(remaining, "```")
		if start < 0 {
			b.WriteString(remaining)
			break
		}
		after := remaining[start+3:]
		nl := strings.IndexByte(after, '\n')
		if nl < 0 {
			b.WriteString(remaining)
			break
		}
		info := strings.ToLower(strings.TrimSpace(after[:nl]))
		bodyStart := start + 3 + nl + 1
		closeIdx := strings.Index(remaining[bodyStart:], "```")
		if closeIdx < 0 {
			b.WriteString(remaining)
			break
		}
		fenceEnd := bodyStart + closeIdx + 3
		body := remaining[bodyStart : bodyStart+closeIdx]

		candidate := info == "json" || info == "" && strings.HasPrefix(strings.TrimSpace(body), "{")
		if !candidate {
			b.WriteString(remaining[:fenceEnd])
			remaining = remaining[fenceEnd:]
			continue
		}

		fenceCalls, fenceRepaired, ok := tryFenceCall(body, tools, lookup)
		if !ok {
			b.WriteString(remaining[:fenceEnd])
			remaining = remaining[fenceEnd:]
			continue
		}
		b.WriteString(remaining[:start])
		calls = append(calls, fenceCalls...)
		repaired = repaired || fenceRepaired
		remaining = remaining[fenceEnd:]
	}

	if len(calls) == 0 {
		return nil, text, false
	}
	return calls, strings.TrimSpace(b.String()), repaired
}

func tryFenceCall(body string, tools []ToolDef, lookup map[string]string) ([]ToolCall, bool, bool) {
	repairedJSON, repaired := repairJSONBody(body)
	if !json.Valid([]byte(repairedJSON)) {
		return nil, false, false
	}
	var doc any
	if err := json.Unmarshal([]byte(repairedJSON), &doc); err != nil {
		return nil, false, false
	}
	calls := make([]ToolCall, 0, 1)
	for _, item := range flattenDocuments(doc) {
		name, _ := splitCallFields(item)
		if !isKnownToolName(name, lookup) {
			continue
		}
		call, callRepaired, err := buildCall(item, tools, lookup)
		if err != nil {
			return nil, false, false
		}
		calls = append(calls, call)
		repaired = repaired || callRepaired
	}
	if len(calls) == 0 {
		return nil, false, false
	}
	return calls, repaired, true
}

// isKnownToolName reports whether name is a declared tool or an alias of one.
func isKnownToolName(name string, lookup map[string]string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return false
	}
	if _, ok := lookup[lower]; ok {
		return true
	}
	target, ok := aliasToCanonical[lower]
	if !ok {
		return false
	}
	_, ok = lookup[target]
	return ok
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
