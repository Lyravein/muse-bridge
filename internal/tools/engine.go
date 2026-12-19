package tools

import (
	"errors"
	"strings"

	"muse-bridge/internal/config"
	"muse-bridge/internal/session"
)

// ErrPolicyViolation marks a parsed tool result that breaks the requested
// tool_choice or parallel_tool_calls contract. Callers treat it as retryable
// once and as a hard failure after that.
var ErrPolicyViolation = errors.New("tools: tool policy violation")

// ValidatePolicy enforces tool_choice and parallel_tool_calls after parsing.
// A nil return means the calls plus prose may be emitted as-is.
func ValidatePolicy(calls []ToolCall, remainingText string, choice ToolChoice, parallel bool) error {
	normalized := normalizeChoice(choice)

	switch normalized.Mode {
	case ChoiceNone:
		if len(calls) > 0 && strings.TrimSpace(remainingText) == "" {
			return ErrPolicyViolation
		}
		return nil
	case ChoiceFunction:
		if normalized.ForcedName == "" {
			return ErrPolicyViolation
		}
		if len(calls) != 1 || !strings.EqualFold(calls[0].Name, normalized.ForcedName) {
			return ErrPolicyViolation
		}
	case ChoiceRequired:
		if len(calls) == 0 {
			return ErrPolicyViolation
		}
	}

	if !parallel && len(calls) > 1 {
		return ErrPolicyViolation
	}
	return nil
}

// HasRecentToolOutput reports whether the conversation contains a client
// tool output turn after the latest user turn.
func HasRecentToolOutput(turns []session.Turn) bool {
	lastUser := -1
	for i, t := range turns {
		if strings.EqualFold(strings.TrimSpace(t.Role), "user") {
			lastUser = i
		}
	}
	for i := lastUser + 1; i < len(turns); i++ {
		if strings.EqualFold(strings.TrimSpace(turns[i].Role), "tool") {
			return true
		}
	}
	return false
}

// NeedsCorrection decides whether exactly one internal repair turn is worth
// running. It returns an empty prompt and false when the result is usable.
func NeedsCorrection(text string, calls []ToolCall, tools []ToolDef, choice ToolChoice, parallel bool, parseOrPolicyErr error) (string, bool) {
	return NeedsCorrectionWithContext(text, calls, tools, choice, parallel, false, parseOrPolicyErr)
}

// NeedsCorrectionWithContext extends NeedsCorrection with knowledge of whether
// the client already supplied a tool result in this user turn.
func NeedsCorrectionWithContext(text string, calls []ToolCall, tools []ToolDef, choice ToolChoice, parallel, hasRecentToolOutput bool, parseOrPolicyErr error) (string, bool) {
	return NeedsCorrectionForMode(config.ModeChat, text, calls, tools, choice, parallel, hasRecentToolOutput, parseOrPolicyErr)
}

// CorrectionDecision describes whether a failed turn should retry once and
// whether the retry must move to a fresh side chat to isolate from an active
// cloud VM tool execution.
type CorrectionDecision struct {
	Prompt       string
	ShouldRetry  bool
	ResetSession bool
}

// NeedsCorrectionForMode extends NeedsCorrectionWithContext with gateway mode
// awareness so code-mode replies that narrate local/cloud VM actions without
// emitting <muse_tool_call> are rescued via one correction turn.
func NeedsCorrectionForMode(mode config.Mode, text string, calls []ToolCall, tools []ToolDef, choice ToolChoice, parallel, hasRecentToolOutput bool, parseOrPolicyErr error) (string, bool) {
	dec := EvaluateCorrection(mode, text, calls, tools, choice, parallel, hasRecentToolOutput, parseOrPolicyErr)
	return dec.Prompt, dec.ShouldRetry
}

// EvaluateCorrection decides whether one internal repair turn should run and
// whether the retry needs a brand-new side chat (for example when Muse started
// running native cloud VM tools in the current thread).
func EvaluateCorrection(mode config.Mode, text string, calls []ToolCall, tools []ToolDef, choice ToolChoice, parallel, hasRecentToolOutput bool, parseOrPolicyErr error) CorrectionDecision {
	if parseOrPolicyErr != nil {
		return CorrectionDecision{
			Prompt:      correctionForViolation(calls, choice, parallel, parseOrPolicyErr),
			ShouldRetry: true,
		}
	}

	normalized := normalizeChoice(choice)
	if normalized.Mode == ChoiceNone {
		if len(calls) > 0 {
			if strings.TrimSpace(text) == "" {
				return CorrectionDecision{
					Prompt:      correctionForViolation(calls, normalized, parallel, ErrPolicyViolation),
					ShouldRetry: true,
				}
			}
			return CorrectionDecision{}
		}
		return CorrectionDecision{}
	}

	if err := ValidatePolicy(calls, text, normalized, parallel); err != nil {
		return CorrectionDecision{
			Prompt:      correctionForViolation(calls, normalized, parallel, err),
			ShouldRetry: true,
		}
	}

	if len(calls) == 0 && len(tools) > 0 {
		if looksLikeSandboxRefusal(text) || (!hasRecentToolOutput && looksLikeVMNotFound(text)) {
			return CorrectionDecision{
				Prompt:      refusalCorrection(normalized),
				ShouldRetry: true,
			}
		}
		if mode == config.ModeCode && looksLikeNarratedVMAction(text, hasRecentToolOutput) {
			return CorrectionDecision{
				Prompt:       vmExecutionCorrection(normalized),
				ShouldRetry:  true,
				ResetSession: true,
			}
		}
	}
	return CorrectionDecision{}
}

func correctionForViolation(calls []ToolCall, choice ToolChoice, parallel bool, cause error) string {
	var b strings.Builder
	b.WriteString("Your previous reply did not satisfy the tool contract. ")
	switch {
	case errors.Is(cause, ErrPolicyViolation) && choice.Mode == ChoiceFunction:
		b.WriteString("Emit exactly one tool call in this turn, named ")
		b.WriteString(choice.ForcedName)
		b.WriteString(", and nothing else. ")
	case errors.Is(cause, ErrPolicyViolation) && choice.Mode == ChoiceNone:
		b.WriteString("Do not emit any tool call in this turn. Answer in prose only. ")
	case errors.Is(cause, ErrPolicyViolation) && choice.Mode == ChoiceRequired:
		b.WriteString("Emit at least one tool call in this turn. ")
	case !parallel && len(calls) > 1:
		b.WriteString("Emit exactly one tool call. Parallel calls are not allowed. ")
	case cause != nil && !errors.Is(cause, ErrPolicyViolation):
		b.WriteString("Your tool call JSON could not be parsed or validated. ")
	}
	b.WriteString("Reply with one valid JSON object inside ")
	b.WriteString(openMuseTag)
	b.WriteString("{\"name\":\"...\",\"arguments\":{...}}")
	b.WriteString(closeMuseTag)
	b.WriteString(" and keep any prose outside the tag.")
	return b.String()
}

func refusalCorrection(choice ToolChoice) string {
	var b strings.Builder
	b.WriteString("You do not need to perform this action yourself. ")
	b.WriteString("The client runs the tool on the user machine. ")
	if choice.Mode == ChoiceFunction && choice.ForcedName != "" {
		b.WriteString("Return one tool call named ")
		b.WriteString(choice.ForcedName)
		b.WriteString(" inside ")
	} else {
		b.WriteString("Return the tool call inside ")
	}
	b.WriteString(openMuseTag)
	b.WriteString("{\"name\":\"<tool>\",\"arguments\":{...}}")
	b.WriteString(closeMuseTag)
	b.WriteString(" instead of refusing. Do not mention your own sandbox or claim you cannot access local files.")
	return b.String()
}

// refusalPhrases are lowercased substrings that indicate Muse is answering as
// if it had no execution bridge. They only matter when zero calls were parsed
// and tools are active.
var refusalPhrases = []string{
	"can't access your local",
	"cannot access your local",
	"can't access local files",
	"cannot access local files",
	"don't have access to your local",
	"do not have access to your local",
	"can't run commands on your",
	"cannot run commands on your",
	"from my sandbox",
	"inside my sandbox",
	"in my sandbox",
	"as an ai, i can't execute",
	"i can't execute code",
	"i cannot execute code",
	"i'm unable to access your files",
	"i am unable to access your files",
	"i can't read files from your",
	"i cannot read files from your",
	"please paste the file",
	"paste the contents",
}

var vmNotFoundPhrases = []string{
	"not found here",
	"tidak ditemukan",
	"does not exist in",
	"doesn't exist in",
	"does not exist here",
	"doesn't exist here",
	"no such file",
	"cannot find ",
	"can't find ",
	"tidak ada di sini",
	"tidak bisa baca",
	"tidak bisa membaca",
	"workspace is empty",
	"empty workspace",
}

func looksLikeSandboxRefusal(text string) bool {
	return containsAnyLower(text, refusalPhrases)
}

func vmExecutionCorrection(choice ToolChoice) string {
	var b strings.Builder
	b.WriteString("STOP using your own cloud VM or built-in Muse tools. ")
	b.WriteString("Your previous reply only announced or ran work in your cloud container without emitting any ")
	b.WriteString(openMuseTag)
	b.WriteString(", so nothing happened on the user's local machine. ")
	b.WriteString("Do NOT invoke any native Muse tool. ")
	if choice.Mode == ChoiceFunction && choice.ForcedName != "" {
		b.WriteString("Emit one client tool call named ")
		b.WriteString(choice.ForcedName)
		b.WriteString(" inside ")
	} else {
		b.WriteString("Emit one or more declared client tool calls inside ")
	}
	b.WriteString(openMuseTag)
	b.WriteString("{\"name\":\"<tool>\",\"arguments\":{...}}")
	b.WriteString(closeMuseTag)
	b.WriteString(" right now and stop immediately to wait for [Tool Output (...)].")
	return b.String()
}

// narratedVMActionAlways flags replies in code mode that announce an upcoming
// inspection/action or reference missing tools inside Muse's own container
// while emitting zero <muse_tool_call> blocks.
var narratedVMActionAlways = []string{
	"cek dulu",
	"saya cek",
	"aku cek",
	"akan cek",
	"isi workspace",
	"di environment ini",
	"belum terpasang di environment",
	"in this environment",
	"not installed in this environment",
	"let me check",
	"let me inspect",
	"let me create",
	"let me run",
	"let me set up",
	"i'll check",
	"i will check",
	"i'll inspect",
	"i will inspect",
	"i'll create",
	"i will create",
	"i'll run",
	"i will run",
	"i'll set up",
	"i will set up",
	"checking the workspace",
}

// narratedVMActionInitial flags first-turn action narration before any client
// tool has run. Gated by !hasRecentToolOutput so genuine final summaries after
// real tool calls are never retried.
var narratedVMActionInitial = []string{
	"sekarang, sekalian",
	"sekarang saya",
	"saya akan membuat",
	"saya buat struktur",
	"buat struktur project",
	"pasang toolchain",
	"creating the project",
	"setting up the project",
	"setting up the ",
	"scaffolding the ",
}

func looksLikeVMNotFound(text string) bool {
	return containsAnyLower(text, vmNotFoundPhrases)
}

func looksLikeNarratedVMAction(text string, hasRecentToolOutput bool) bool {
	if containsAnyLower(text, narratedVMActionAlways) {
		return true
	}
	if !hasRecentToolOutput && containsAnyLower(text, narratedVMActionInitial) {
		return true
	}
	return false
}

func containsAnyLower(text string, phrases []string) bool {
	lower := strings.ToLower(text)
	if strings.TrimSpace(lower) == "" {
		return false
	}
	for _, phrase := range phrases {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}
