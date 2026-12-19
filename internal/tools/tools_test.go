package tools

import (
	"strings"
	"testing"

	"muse-bridge/internal/config"
	"muse-bridge/internal/session"
)

func sampleTools() []ToolDef {
	return []ToolDef{
		{
			Name:        "read_file",
			Description: "Read a file from the local workspace",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":  map[string]any{"type": "string"},
					"limit": map[string]any{"type": "integer"},
				},
				"required": []string{"path"},
			},
		},
		{
			Name:        "terminal",
			Description: "Run a shell command in the local workspace",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{"type": "string"},
				},
				"required": []string{"command"},
			},
		},
	}
}

func TestBuildPrompt_CodeVsChatFraming(t *testing.T) {
	tools := sampleTools()
	code := BuildPrompt(PromptOptions{
		Mode:              config.ModeCode,
		IsNewSession:      true,
		TopInstructions:   "Be terse.",
		SystemTurns:       []string{"You are pair programming with the user."},
		Tools:             tools,
		ToolChoice:        ToolChoice{Mode: "auto"},
		ParallelToolCalls: true,
		IncludeTools:      true,
		Turns:             []session.Turn{{Role: "user", Text: "open main.go"}},
	})
	lower := strings.ToLower(code)
	if !strings.Contains(lower, "<muse_tool_call>") {
		t.Fatalf("code prompt missing <muse_tool_call> bridge framing:\n%s", code)
	}
	for _, want := range []string{"must not", "sandbox", "local"} {
		if !strings.Contains(lower, want) {
			t.Fatalf("code prompt missing %q in execution-bridge framing:\n%s", want, code)
		}
	}
	if !strings.Contains(code, "<system_instructions>") {
		t.Fatalf("new session prompt missing <system_instructions>:\n%s", code)
	}
	if !strings.Contains(code, "Be terse.") {
		t.Fatalf("new session prompt missing top-level instructions:\n%s", code)
	}
	if !strings.Contains(code, "You are pair programming with the user.") {
		t.Fatalf("new session prompt missing system turn:\n%s", code)
	}
	if !strings.Contains(code, "[Available Tools]") || !strings.Contains(code, "read_file") {
		t.Fatalf("new session prompt missing tool schema block:\n%s", code)
	}

	chat := BuildPrompt(PromptOptions{
		Mode:              config.ModeChat,
		IsNewSession:      true,
		Tools:             tools,
		ToolChoice:        ToolChoice{Mode: "auto"},
		ParallelToolCalls: true,
		IncludeTools:      true,
		Turns:             []session.Turn{{Role: "user", Text: "hello"}},
	})
	chatLower := strings.ToLower(chat)
	if !strings.Contains(chatLower, "built-in") || !strings.Contains(chatLower, "muse") {
		t.Fatalf("chat prompt must keep Muse built-in capabilities open:\n%s", chat)
	}
	if !strings.Contains(chatLower, "<muse_tool_call>") {
		t.Fatalf("chat prompt must document the bridge tag when tools exist:\n%s", chat)
	}
	if strings.Contains(chatLower, "must not run commands") {
		t.Fatalf("chat prompt must not carry the strict code-mode sandbox prohibition:\n%s", chat)
	}

	follow := BuildPrompt(PromptOptions{
		Mode:              config.ModeCode,
		IsNewSession:      false,
		Tools:             tools,
		ToolChoice:        ToolChoice{Mode: "auto"},
		ParallelToolCalls: true,
		IncludeTools:      true,
		Turns:             []session.Turn{{Role: "user", Text: "next"}},
	})
	if strings.Contains(follow, "<system_instructions>") {
		t.Fatalf("follow-up prompt must omit <system_instructions>:\n%s", follow)
	}
	if !strings.Contains(follow, "read_file") {
		t.Fatalf("follow-up prompt must keep a concise tool reminder:\n%s", follow)
	}

	noSchema := BuildPrompt(PromptOptions{
		Mode:              config.ModeCode,
		IsNewSession:      false,
		Tools:             tools,
		ToolChoice:        ToolChoice{Mode: "auto"},
		ParallelToolCalls: true,
		IncludeTools:      false,
		Turns:             []session.Turn{{Role: "user", Text: "next"}},
	})
	if strings.Contains(noSchema, "[Available Tools]") {
		t.Fatalf("IncludeTools=false leaked the full schema block:\n%s", noSchema)
	}
	if strings.Contains(noSchema, "\"properties\"") {
		t.Fatalf("IncludeTools=false leaked schema JSON:\n%s", noSchema)
	}

	strict := BuildPrompt(PromptOptions{
		Mode:              config.ModeCode,
		IsNewSession:      false,
		Tools:             tools,
		ToolChoice:        ToolChoice{Mode: "required"},
		ParallelToolCalls: false,
		IncludeTools:      true,
		Turns:             []session.Turn{{Role: "user", Text: "next"}},
	})
	if !strings.Contains(strings.ToLower(strict), "exactly one tool call") {
		t.Fatalf("parallel_tool_calls=false must be stated in the prompt:\n%s", strict)
	}
}

func TestBuildPrompt_ToolResultNameMapping(t *testing.T) {
	tools := sampleTools()
	prompt := BuildPrompt(PromptOptions{
		Mode:              config.ModeCode,
		IsNewSession:      false,
		Tools:             tools,
		ToolChoice:        ToolChoice{Mode: "auto"},
		ParallelToolCalls: true,
		Turns: []session.Turn{
			{Role: "user", Text: "list files"},
			{
				Role:         "assistant",
				Text:         "On it.",
				ToolCallsRaw: `[{"id":"call_1","name":"terminal","arguments":"{\"command\":\"ls\"}"}]`,
			},
			{Role: "tool", ToolCallID: "call_1", Text: "main.go\nREADME.md"},
			{Role: "assistant", Text: "Two files."},
			{Role: "user", Text: "thanks"},
		},
	})
	if !strings.Contains(prompt, "[Tool Output (terminal)]") {
		t.Fatalf("tool result block did not map call id to tool name:\n%s", prompt)
	}
	if !strings.Contains(prompt, "main.go") {
		t.Fatalf("tool output text missing from prompt:\n%s", prompt)
	}

	// Delta-only follow-up turn must still resolve the tool name via AllTurns.
	allTurns := []session.Turn{
		{Role: "user", Text: "run cargo new"},
		{
			Role:         "assistant",
			ToolCallsRaw: `[{"id":"call_99","name":"shell","arguments":"{\"command\":\"cargo new kalkulator\"}"}]`,
		},
		{Role: "tool", ToolCallID: "call_99", Text: "Creating binary package"},
	}
	deltaPrompt := BuildPrompt(PromptOptions{
		Mode:              config.ModeCode,
		IsNewSession:      false,
		Tools:             tools,
		ToolChoice:        ToolChoice{Mode: "auto"},
		ParallelToolCalls: true,
		Turns:             allTurns[2:],
		AllTurns:          allTurns,
	})
	if !strings.Contains(deltaPrompt, "[Tool Output (shell)]") {
		t.Fatalf("delta tool output failed to resolve tool name from AllTurns:\n%s", deltaPrompt)
	}
	if strings.Contains(deltaPrompt, "[Tool Output (unknown)]") {
		t.Fatalf("delta tool output fell back to unknown:\n%s", deltaPrompt)
	}
}

func TestSchemaHashStableAndChanges(t *testing.T) {
	tools := sampleTools()
	h1 := SchemaHash(tools)
	if h1 == "" {
		t.Fatal("SchemaHash returned empty string")
	}
	if SchemaHash(sampleTools()) != h1 {
		t.Fatal("SchemaHash is not deterministic for equal tool sets")
	}
	changed := sampleTools()
	changed[0].Description += " (v2)"
	if SchemaHash(changed) == h1 {
		t.Fatal("SchemaHash did not change when the tool schema changed")
	}
	if SchemaHash(nil) == "" {
		t.Fatal("SchemaHash(nil) must still produce a stable hash")
	}
}

func TestBuildPrompt_CodeModePlacesSystemBeforeToolsAndRemindsBridge(t *testing.T) {
	tools := sampleTools()
	prompt := BuildPrompt(PromptOptions{
		Mode:              config.ModeCode,
		IsNewSession:      true,
		Tools:             tools,
		ToolChoice:        ToolChoice{Mode: "auto"},
		ParallelToolCalls: true,
		IncludeTools:      true,
		Turns: []session.Turn{
			{Role: "system", Text: "OpenCode huge system prompt anchor."},
			{Role: "user", Text: "Read go.mod using read_file."},
		},
	})
	sysIdx := strings.Index(prompt, "OpenCode huge system prompt anchor.")
	toolsIdx := strings.Index(prompt, "[Available Tools]")
	remIdx := strings.Index(prompt, "[Bridge Output Reminder]")
	userIdx := strings.Index(prompt, "User: Read go.mod using read_file.")
	if sysIdx < 0 || toolsIdx < 0 || remIdx < 0 || userIdx < 0 {
		t.Fatalf("missing expected prompt sections in:\n%s", prompt)
	}
	if !(sysIdx < toolsIdx && toolsIdx < remIdx && remIdx < userIdx) {
		t.Fatalf("expected system (%d) < tools (%d) < bridge reminder (%d) < user (%d):\n%s", sysIdx, toolsIdx, remIdx, userIdx, prompt)
	}
	lower := strings.ToLower(prompt)
	if strings.Contains(lower, "only when a listed tool is genuinely needed") {
		t.Fatalf("code mode auto policy must not use weak reluctance phrasing:\n%s", prompt)
	}
	ruleIdx := strings.Index(prompt, "[Execution Bridge Rule]")
	if ruleIdx <= userIdx {
		t.Fatalf("expected post-user [Execution Bridge Rule] (%d) after User turn (%d):\n%s", ruleIdx, userIdx, prompt)
	}
	if strings.Contains(lower, "you are muse") {
		t.Fatalf("code mode must not reinforce Muse cloud-agent persona:\n%s", prompt)
	}
	if !strings.Contains(prompt[ruleIdx:], "Declared client tools: read_file, terminal") {
		t.Fatalf("post-user bridge rule must list declared client tools:\n%s", prompt[ruleIdx:])
	}
}
