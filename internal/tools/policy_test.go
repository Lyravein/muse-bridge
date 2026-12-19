package tools

import (
	"errors"
	"strings"
	"testing"

	"muse-bridge/internal/config"
)

func call(name string) ToolCall {
	return ToolCall{ID: "call_" + name, Name: name, Arguments: "{}"}
}

func TestValidatePolicy_ForcedFunctionExactOneAndParallelFalse(t *testing.T) {
	forced := ToolChoice{Mode: "function", ForcedName: "X"}

	if err := ValidatePolicy([]ToolCall{call("X")}, "", forced, true); err != nil {
		t.Fatalf("single forced call rejected: %v", err)
	}
	for _, calls := range [][]ToolCall{{call("X"), call("Y")}, {call("X"), call("X")}, nil} {
		err := ValidatePolicy(calls, "", forced, true)
		if !errors.Is(err, ErrPolicyViolation) {
			t.Fatalf("forced choice with %d calls = %v, want ErrPolicyViolation", len(calls), err)
		}
	}

	for _, mode := range []string{"auto", "required"} {
		choice := ToolChoice{Mode: mode}
		if err := ValidatePolicy([]ToolCall{call("A"), call("B")}, "", choice, false); !errors.Is(err, ErrPolicyViolation) {
			t.Fatalf("parallel=false mode=%s multiple calls = %v, want ErrPolicyViolation", mode, err)
		}
		if err := ValidatePolicy([]ToolCall{call("A")}, "", choice, false); err != nil {
			t.Fatalf("parallel=false mode=%s single call rejected: %v", mode, err)
		}
	}
	if err := ValidatePolicy(nil, "", ToolChoice{Mode: "auto"}, false); err != nil {
		t.Fatalf("parallel=false auto with no calls rejected: %v", err)
	}
	if err := ValidatePolicy(nil, "just prose", ToolChoice{Mode: "required"}, false); !errors.Is(err, ErrPolicyViolation) {
		t.Fatalf("required with no calls = %v, want ErrPolicyViolation", err)
	}
	if err := ValidatePolicy(nil, "just prose", ToolChoice{Mode: "none"}, false); err != nil {
		t.Fatalf("none with prose rejected: %v", err)
	}
	if err := ValidatePolicy([]ToolCall{call("A")}, "", ToolChoice{Mode: "none"}, false); !errors.Is(err, ErrPolicyViolation) {
		t.Fatalf("none with calls and empty prose = %v, want ErrPolicyViolation", err)
	}
	if err := ValidatePolicy([]ToolCall{call("A")}, "here is text", ToolChoice{Mode: "none"}, false); err != nil {
		t.Fatalf("none with calls plus prose rejected: %v", err)
	}
}

func TestValidatePolicy_RequiredRespectsParallelSingle(t *testing.T) {
	required := ToolChoice{Mode: "required"}
	if err := ValidatePolicy([]ToolCall{call("A"), call("B")}, "", required, true); err != nil {
		t.Fatalf("required with parallel=true multiple calls rejected: %v", err)
	}
	if err := ValidatePolicy([]ToolCall{call("A"), call("B")}, "", required, false); !errors.Is(err, ErrPolicyViolation) {
		t.Fatalf("required with parallel=false multiple calls = %v, want ErrPolicyViolation", err)
	}
	if err := ValidatePolicy(nil, "", required, true); !errors.Is(err, ErrPolicyViolation) {
		t.Fatalf("required with zero calls = %v, want ErrPolicyViolation", err)
	}
}

func TestNeedsCorrection_DoesNotRetryValidForcedCall(t *testing.T) {
	valid := []ToolCall{call("read_file")}
	for _, choice := range []ToolChoice{
		{Mode: "required"},
		{Mode: "function", ForcedName: "read_file"},
	} {
		prompt, retry := NeedsCorrection("", valid, sampleTools(), choice, true, nil)
		if retry {
			t.Fatalf("choice %+v: retry = true for a valid call, prompt=%q", choice, prompt)
		}
		if prompt != "" {
			t.Fatalf("choice %+v: correction prompt %q set without retry", choice, prompt)
		}
	}

	dup := []ToolCall{call("X"), call("X")}
	prompt, retry := NeedsCorrection("", dup, sampleTools(), ToolChoice{Mode: "function", ForcedName: "X"}, true, ErrPolicyViolation)
	if !retry {
		t.Fatal("duplicate forced calls must trigger a retry")
	}
	if !strings.Contains(strings.ToLower(prompt), "tool") {
		t.Fatalf("correction prompt must be actionable: %q", prompt)
	}

	_, retry = NeedsCorrection("", []ToolCall{call("A"), call("B")}, sampleTools(), ToolChoice{Mode: "auto"}, false, ErrPolicyViolation)
	if !retry {
		t.Fatal("parallel violation must trigger a retry")
	}

	_, retry = NeedsCorrection("<muse_tool_call>{broken", nil, sampleTools(), ToolChoice{Mode: "auto"}, true, errParse)
	if !retry {
		t.Fatal("parse error must trigger a retry")
	}

	refusal := "I can't access your local files from my sandbox, but you can paste them."
	refPrompt, retry := NeedsCorrection(refusal, nil, sampleTools(), ToolChoice{Mode: "required"}, true, nil)
	if !retry {
		t.Fatal("local-sandbox refusal with zero calls must trigger a retry")
	}
	if !strings.Contains(strings.ToLower(refPrompt), "muse_tool_call") {
		t.Fatalf("refusal correction must re-teach the bridge tag: %q", refPrompt)
	}

	_, retry = NeedsCorrection(refusal, nil, nil, ToolChoice{Mode: "auto"}, true, nil)
	if retry {
		t.Fatal("refusal without active tools must not trigger a retry")
	}
}

func TestNeedsCorrectionWithContext_VMNotFoundTriggersBeforeToolOutputOnly(t *testing.T) {
	for _, reply := range []string{
		"File go.mod tidak ditemukan di sini, jadi aku tidak bisa baca nama modulnya.",
		"go.mod not found here, so I can't read its first line.",
		"That path does not exist in this workspace.",
	} {
		prompt, retry := NeedsCorrectionWithContext(reply, nil, sampleTools(), ToolChoice{Mode: "auto"}, true, false, nil)
		if !retry {
			t.Fatalf("reply %q without prior tool output must trigger retry", reply)
		}
		if !strings.Contains(strings.ToLower(prompt), "<muse_tool_call>") {
			t.Fatalf("correction prompt must teach <muse_tool_call>: %q", prompt)
		}

		_, retryAfterTool := NeedsCorrectionWithContext(reply, nil, sampleTools(), ToolChoice{Mode: "auto"}, true, true, nil)
		if retryAfterTool {
			t.Fatalf("reply %q AFTER tool output must not trigger retry", reply)
		}
	}
}

func TestNeedsCorrectionForMode_RescuesNarratedVMActionInCodeMode(t *testing.T) {
	for _, reply := range []string{
		"Bikin project kalkulator Rust di folder kalkulator sekarang, sekalian saya cek dulu isi workspace dan ketersediaan Cargo.",
		"Cargo belum terpasang di environment ini, jadi saya buat struktur project-nya manual.",
		"Let me check the workspace and create the Rust project first.",
	} {
		dec := EvaluateCorrection(config.ModeCode, reply, nil, sampleTools(), ToolChoice{Mode: "auto"}, true, false, nil)
		if !dec.ShouldRetry || !dec.ResetSession {
			t.Fatalf("ModeCode narrated VM reply %q must trigger fresh-session retry, got %+v", reply, dec)
		}
		if !strings.Contains(dec.Prompt, "<muse_tool_call>") || !strings.Contains(strings.ToLower(dec.Prompt), "cloud vm") {
			t.Fatalf("unexpected correction prompt: %q", dec.Prompt)
		}

		_, chatRetry := NeedsCorrectionForMode(config.ModeChat, reply, nil, sampleTools(), ToolChoice{Mode: "auto"}, true, false, nil)
		if chatRetry {
			t.Fatalf("ModeChat reply %q must not trigger code-mode VM narration retry", reply)
		}
	}

	// Conceptual answer and genuine post-tool summary must NOT retry.
	for _, tc := range []struct {
		reply     string
		afterTool bool
	}{
		{"Ownership di Rust berarti setiap nilai memiliki satu pemilik pada satu waktu.", false},
		{"Selesai. Project kalkulator Rust di folder kalkulator sudah selesai dan cargo build berhasil.", true},
	} {
		if _, retry := NeedsCorrectionForMode(config.ModeCode, tc.reply, nil, sampleTools(), ToolChoice{Mode: "auto"}, true, tc.afterTool, nil); retry {
			t.Fatalf("benign reply %q (afterTool=%v) must not trigger retry", tc.reply, tc.afterTool)
		}
	}

	// Parse error should retry in-place without resetting the side chat.
	parseDec := EvaluateCorrection(config.ModeCode, "<muse_tool_call>{broken", nil, sampleTools(), ToolChoice{Mode: "auto"}, true, false, errParse)
	if !parseDec.ShouldRetry || parseDec.ResetSession {
		t.Fatalf("parse error expected ShouldRetry=true ResetSession=false, got %+v", parseDec)
	}
}

var errParse = errors.New("parse failed")
