// Package tools implements the emulated tool-calling engine: prompt framing
// for chat vs code mode, tolerant parsing with JSON repair, strict tool_choice
// and parallel_tool_calls policy validation, and a prefix-holding stream
// filter. Muse does not expose native tool calls, so the bridge teaches the
// model a single text convention and validates whatever comes back.
package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"

	"muse-bridge/internal/config"
	"muse-bridge/internal/session"
)

// ToolChoice modes accepted from OpenAI clients.
const (
	ChoiceAuto     = "auto"
	ChoiceNone     = "none"
	ChoiceRequired = "required"
	ChoiceFunction = "function"
)

// ToolDef is one client tool exposed to Muse through prompt framing.
type ToolDef struct {
	Name        string
	Description string
	Parameters  map[string]any
}

// ToolCall is one normalized call parsed out of assistant text.
type ToolCall struct {
	ID        string
	Name      string
	Arguments string
}

// ToolChoice is the normalized tool_choice request.
type ToolChoice struct {
	Mode       string
	ForcedName string
}

// PromptOptions carries everything needed to build one chat.stream prompt.
type PromptOptions struct {
	Mode              config.Mode
	IsNewSession      bool
	TopInstructions   string
	SystemTurns       []string
	Tools             []ToolDef
	ToolChoice        ToolChoice
	ParallelToolCalls bool
	IncludeTools      bool
	Turns             []session.Turn
	// AllTurns optionally holds the full conversation history so delta turns
	// with role="tool" can resolve their original assistant tool name.
	AllTurns          []session.Turn
}

const (
	toolOutputPrefix = "[Tool Output ("
)

// SchemaHash returns a stable short hash of the tool set so a session can
// re-inject schemas only when the definitions actually changed.
func SchemaHash(tools []ToolDef) string {
	normalized := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		normalized = append(normalized, map[string]any{
			"name":        t.Name,
			"description": t.Description,
			"parameters":  t.Parameters,
		})
	}
	blob, err := json.Marshal(normalized)
	if err != nil {
		// Unmarshalable schemas still must not collide silently, so fall back
		// to names only rather than returning an empty hash.
		names := make([]string, 0, len(tools))
		for _, t := range tools {
			names = append(names, t.Name)
		}
		sort.Strings(names)
		blob = []byte(strings.Join(names, "\x00"))
	}
	sum := sha256.Sum256(blob)
	return hex.EncodeToString(sum[:8])
}

// BuildPrompt renders the flattened prompt for one turn. The first turn (or a
// schema/content change) carries full framing and tool schemas; follow-up turns
// carry a short reminder so the side chat stays small.
func BuildPrompt(opts PromptOptions) string {
	var b strings.Builder
	active := len(opts.Tools) > 0

	if opts.IsNewSession {
		b.WriteString("<system_instructions>\n")
		if opts.Mode == config.ModeCode {
			b.WriteString(codeFraming)
		} else {
			b.WriteString(chatFraming)
		}
		if len(opts.SystemTurns) > 0 {
			b.WriteString("\n")
			for _, turn := range opts.SystemTurns {
				trimmed := strings.TrimSpace(turn)
				if trimmed == "" {
					continue
				}
				b.WriteString(trimmed)
				b.WriteString("\n")
			}
		}
		if top := strings.TrimSpace(opts.TopInstructions); top != "" {
			b.WriteString("\nAdditional top-level instructions from the client:\n")
			b.WriteString(top)
			b.WriteString("\n")
		}
		b.WriteString("</system_instructions>\n\n")
	}

	allTurns := opts.AllTurns
	if len(allTurns) == 0 {
		allTurns = opts.Turns
	}
	sysTurns, convTurns := splitSystemTurns(opts.Turns)
	if len(sysTurns) > 0 {
		b.WriteString(renderTurns(sysTurns, allTurns))
	}

	if active {
		b.WriteString(buildToolPolicy(opts, opts.IsNewSession && opts.IncludeTools))
	}

	if opts.IsNewSession && opts.IncludeTools && active {
		b.WriteString(renderSchemas(opts.Tools))
	} else if active {
		b.WriteString(renderReminder(opts.Tools))
	}

	if active && opts.Mode == config.ModeCode && normalizeChoice(opts.ToolChoice).Mode != ChoiceNone {
		b.WriteString("[Bridge Output Reminder]\n")
		b.WriteString("Do not invoke any of your own native/cloud VM tools or inspect/create files in your own container. Emit <muse_tool_call>{\"name\":\"<tool_name>\",\"arguments\":{...}}</muse_tool_call> to call a client tool on the user's machine.\n\n")
	}

	b.WriteString(renderTurns(convTurns, allTurns))

	if active && opts.Mode == config.ModeCode && normalizeChoice(opts.ToolChoice).Mode != ChoiceNone {
		names := make([]string, 0, len(opts.Tools))
		for _, t := range opts.Tools {
			names = append(names, t.Name)
		}
		b.WriteString("[Execution Bridge Rule]\n")
		b.WriteString("STOP: Do NOT call any built-in/native cloud VM tools (no shell, bash, file creation, project scaffolding, or workspace check in the cloud container). The cloud container is not the user's computer.\n")
		b.WriteString("Declared client tools: ")
		b.WriteString(strings.Join(names, ", "))
		b.WriteString("\n")
		b.WriteString("If the request above requires inspecting, creating, editing, or running anything on the user's machine, respond NOW with <muse_tool_call>{\"name\":\"<tool_name>\",\"arguments\":{...}}</muse_tool_call> using ONLY the declared client tools, then stop immediately and wait for [Tool Output (...)]. Never send a progress message without <muse_tool_call>.\n")
	}

	return strings.TrimRight(b.String(), "\n")
}

func buildToolPolicy(opts PromptOptions, full bool) string {
	var b strings.Builder
	if full {
		b.WriteString("[Tool Policy]\n")
	} else {
		b.WriteString("[Tool Policy Reminder]\n")
	}
	choice := normalizeChoice(opts.ToolChoice)
	switch choice.Mode {
	case ChoiceNone:
		b.WriteString("Do not request any tool call this turn. Answer in prose only.\n")
	case ChoiceRequired:
		b.WriteString("You must request at least one tool call this turn before finishing.\n")
	case ChoiceFunction:
		b.WriteString("You must request exactly one tool call named ")
		b.WriteString(choice.ForcedName)
		b.WriteString(" this turn, and no other call.\n")
	default:
		if opts.Mode == config.ModeCode {
			b.WriteString("Your own cloud sandbox has no project files. Whenever the task involves files, directories, code, git, builds, tests, or local commands, request a matching client tool via <muse_tool_call> first before answering; only skip tool calls for pure conceptual questions or after receiving [Tool Output (...)].\n")
		} else {
			b.WriteString("Request a tool call only when a listed tool is genuinely needed.\n")
		}
	}
	if !opts.ParallelToolCalls {
		b.WriteString("Make exactly one tool call at a time; parallel calls are not allowed.\n")
	}
	b.WriteString("\n")
	return b.String()
}

func renderSchemas(tools []ToolDef) string {
	var b strings.Builder
	b.WriteString("[Available Tools]\n")
	for _, t := range tools {
		b.WriteString("- ")
		b.WriteString(t.Name)
		if desc := strings.TrimSpace(t.Description); desc != "" {
			b.WriteString(": ")
			b.WriteString(desc)
		}
		b.WriteString("\n")
		if params := encodeSchema(t.Parameters); params != "" {
			b.WriteString("  parameters: ")
			b.WriteString(params)
			b.WriteString("\n")
		}
	}
	b.WriteString("\n")
	return b.String()
}

func renderReminder(tools []ToolDef) string {
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		names = append(names, t.Name)
	}
	var b strings.Builder
	b.WriteString("[Available Tools reminder] ")
	b.WriteString(strings.Join(names, ", "))
	b.WriteString("\n\n")
	return b.String()
}

func encodeSchema(params map[string]any) string {
	if len(params) == 0 {
		return ""
	}
	blob, err := json.Marshal(params)
	if err != nil {
		return ""
	}
	return string(blob)
}

// renderTurns flattens normalized turns. Tool results are rewritten to
// "[Tool Output (<name>)]" so Muse sees which tool produced the payload even
// though it never saw a native tool_result channel.
func splitSystemTurns(turns []session.Turn) (sysTurns, convTurns []session.Turn) {
	for _, t := range turns {
		role := strings.ToLower(strings.TrimSpace(t.Role))
		if role == "system" || role == "developer" {
			sysTurns = append(sysTurns, t)
		} else {
			convTurns = append(convTurns, t)
		}
	}
	return sysTurns, convTurns
}

func renderTurns(turns, allTurns []session.Turn) string {
	names := toolNameIndex(allTurns)
	var b strings.Builder
	for _, t := range turns {
		text := strings.TrimSpace(t.Text)
		switch strings.ToLower(t.Role) {
		case "tool":
			name := names[t.ToolCallID]
			if name == "" {
				name = "unknown"
			}
			b.WriteString(toolOutputPrefix)
			b.WriteString(name)
			b.WriteString(")]\n")
			b.WriteString(text)
			b.WriteString("\n\n")
		case "assistant":
			if text != "" {
				b.WriteString("Assistant: ")
				b.WriteString(text)
				b.WriteString("\n")
			}
			if calls := strings.TrimSpace(t.ToolCallsRaw); calls != "" {
				b.WriteString("Assistant tool calls: ")
				b.WriteString(calls)
				b.WriteString("\n")
			}
			b.WriteString("\n")
		case "system", "developer":
			if text != "" {
				b.WriteString("System: ")
				b.WriteString(text)
				b.WriteString("\n\n")
			}
		default:
			b.WriteString("User: ")
			b.WriteString(text)
			b.WriteString("\n\n")
		}
	}
	return b.String()
}

type rawCallID struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// toolNameIndex maps assistant call ids to tool names across the transcript so
// later tool results can be labeled.
func toolNameIndex(turns []session.Turn) map[string]string {
	out := map[string]string{}
	for _, t := range turns {
		raw := strings.TrimSpace(t.ToolCallsRaw)
		if raw == "" {
			continue
		}
		var calls []rawCallID
		if err := json.Unmarshal([]byte(raw), &calls); err != nil {
			continue
		}
		for _, c := range calls {
			if c.ID != "" {
				out[c.ID] = c.Name
			}
		}
	}
	return out
}

func normalizeChoice(choice ToolChoice) ToolChoice {
	mode := strings.ToLower(strings.TrimSpace(choice.Mode))
	if mode == "" {
		mode = ChoiceAuto
	}
	return ToolChoice{Mode: mode, ForcedName: strings.TrimSpace(choice.ForcedName)}
}
