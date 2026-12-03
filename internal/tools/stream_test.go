package tools

import (
	"strings"
	"testing"
)

func TestStreamFilter_SplitTagAndLessThanProse(t *testing.T) {
	f := NewStreamFilter(true, ToolChoice{Mode: "auto"}, []string{"read_file"})

	var emitted strings.Builder
	emitted.WriteString(f.Push("Checking files... if a < b "))
	emitted.WriteString(f.Push("then <muse_"))
	held := f.Push("tool_call>{\"name\":\"read_file\"}</muse_tool_call>")
	if held != "" {
		t.Fatalf("tool block leaked into stream: %q", held)
	}
	if got := emitted.String(); got != "Checking files... if a < b then " {
		t.Fatalf("streamed prose = %q, want %q", got, "Checking files... if a < b then ")
	}
	if got := f.Flush(); strings.Contains(got, "muse_tool_call") {
		t.Fatalf("Flush leaked the tool block: %q", got)
	}

	g := NewStreamFilter(true, ToolChoice{Mode: "auto"}, []string{"read_file"})
	got := g.Push("<not_a_tool>") + g.Flush()
	if got != "<not_a_tool>" {
		t.Fatalf("falsified tag prefix = %q, want immediate flush", got)
	}
}

func TestStreamFilter_BuffersCandidateJSONFenceAndFlushesCodeFence(t *testing.T) {
	goText := "Intro\n```go\nfmt.Println(1)\n```\n"
	f := NewStreamFilter(true, ToolChoice{Mode: "auto"}, []string{"read_file"})
	if got := f.Push(goText); got != goText {
		t.Fatalf("go fence = %q, want %q flushed immediately", got, goText)
	}

	j := NewStreamFilter(true, ToolChoice{Mode: "auto"}, []string{"read_file"})
	head := j.Push("Intro\n```json\n{\"name\":\"read_file\"}\n```")
	if head != "Intro\n" {
		t.Fatalf("json fence head = %q, want only the prose prefix", head)
	}
	if tail := j.Flush(); strings.Contains(tail, "read_file") {
		t.Fatalf("known-tool json fence leaked on flush: %q", tail)
	}

	unknown := NewStreamFilter(true, ToolChoice{Mode: "auto"}, []string{"read_file"})
	out := unknown.Push("A\n```json\n{\"theme\":\"dark\"}\n```\nB") + unknown.Flush()
	if !strings.Contains(out, `{"theme":"dark"}`) {
		t.Fatalf("non-tool json fence was swallowed: %q", out)
	}
	if !strings.HasSuffix(out, "B") {
		t.Fatalf("trailing prose after released fence lost: %q", out)
	}
}

func TestStreamFilter_StrictChoicesBufferAllOutput(t *testing.T) {
	toolBlock := "\n```json\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a\"}}\n```"
	for _, choice := range []ToolChoice{
		{Mode: "required"},
		{Mode: "function", ForcedName: "read_file"},
	} {
		f := NewStreamFilter(true, choice, []string{"read_file"})
		if got := f.Push("Working on it. "); got != "" {
			t.Fatalf("choice %+v streamed speculative prose: %q", choice, got)
		}
		if got := f.Push(toolBlock); got != "" {
			t.Fatalf("choice %+v streamed buffered tool block: %q", choice, got)
		}
		if got := f.Flush(); got != "" {
			t.Fatalf("choice %+v emitted before validation: %q", choice, got)
		}
		if pending := f.Pending(); !strings.Contains(pending, "Working on it.") {
			t.Fatalf("choice %+v lost buffered prose: %q", choice, pending)
		}
	}
}

func TestStreamFilter_PartialFenceAndTagAtChunkBoundary(t *testing.T) {
	f := NewStreamFilter(true, ToolChoice{Mode: "auto"}, []string{"read_file"})
	if got := f.Push("hello ``"); got != "hello " {
		t.Fatalf("partial backticks = %q, want prose with fence prefix held", got)
	}
	if got := f.Push("`json\n{\"name\""); got != "" {
		t.Fatalf("partial json fence leaked: %q", got)
	}
	if got := f.Push(":\"read_file\"}\n```\nBye"); strings.Contains(got, "read_file") {
		t.Fatalf("known-tool fence leaked mid-stream: %q", got)
	}
	if got := f.Flush(); strings.Contains(got, "read_file") {
		t.Fatalf("known-tool fence leaked on flush: %q", got)
	}
}

func TestStreamFilter_NoToolsFlushesEverything(t *testing.T) {
	f := NewStreamFilter(false, ToolChoice{Mode: "auto"}, nil)
	in := "a < b <muse_tool_call>{\"name\":\"x\"}</muse_tool_call>"
	if got := f.Push(in); got != in {
		t.Fatalf("no-tools filter held text: got %q want %q", got, in)
	}
	if got := f.Flush(); got != "" {
		t.Fatalf("no-tools flush = %q, want empty", got)
	}
}

func TestStreamFilter_SameChunkProseBeforeToolTagIsPreserved(t *testing.T) {
	for _, tag := range []string{"muse_tool_call", "tool_call"} {
		f := NewStreamFilter(true, ToolChoice{Mode: "auto"}, []string{"read_file"})
		emitted := f.Push("Intro prose: <"+tag+">{\"name\":\"read_file\"}</"+tag+">") + f.Flush()
		if emitted != "Intro prose: " {
			t.Fatalf("tag=%s single-chunk prose before tool tag = %q, want %q", tag, emitted, "Intro prose: ")
		}
	}
}
