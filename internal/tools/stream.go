package tools

import (
	"encoding/json"
	"strings"
)

// streamState is the position of the filter relative to a holdable construct.
type streamState int

const (
	stateProse streamState = iota
	stateTag
	stateFence
)

// StreamFilter turns upstream assistant deltas into text that is safe to emit
// live. Prose streams immediately. A partial or confirmed <muse_tool_call>,
// <tool_call>, or candidate ```json fence is held until it closes or is
// disproven, so a tool block never reaches the client as prose. In strict
// modes (tool_choice required or a named function) nothing is emitted at all
// until the caller validates the turn and releases it with Commit.
type StreamFilter struct {
	hasTools bool
	strict   bool
	known    map[string]bool

	state         streamState
	closer        string
	held          string
	fenceBodyFrom int
	strictBuf     string
	// inOpenFence is true after a non-JSON fence opener was streamed, so the
	// matching bare ``` line is prose instead of a candidate JSON fence.
	inOpenFence bool
}

// NewStreamFilter builds a filter for one assistant turn. When hasTools is
// false every delta is passed through untouched.
func NewStreamFilter(hasTools bool, choice ToolChoice, knownTools []string) *StreamFilter {
	mode := normalizeChoice(choice).Mode
	known := make(map[string]bool, len(knownTools))
	for _, name := range knownTools {
		trimmed := strings.TrimSpace(name)
		if trimmed != "" {
			known[strings.ToLower(trimmed)] = true
		}
	}
	return &StreamFilter{
		hasTools: hasTools,
		strict:   hasTools && (mode == ChoiceRequired || mode == ChoiceFunction),
		known:    known,
	}
}

// Push consumes one upstream delta and returns the text safe to emit now.
func (f *StreamFilter) Push(delta string) string {
	if !f.hasTools {
		return delta
	}
	if f.strict {
		f.strictBuf += delta
		return ""
	}
	f.held += delta
	return f.drain(false)
}

// Flush returns any remaining prose that is safe at end of stream. Strict
// modes deliberately return nothing: buffered output may only be released
// after validation succeeds.
func (f *StreamFilter) Flush() string {
	if !f.hasTools || f.strict {
		return ""
	}
	return f.drain(true)
}

// Pending exposes held output for the caller to inspect. Strict modes use it
// as the validation input; auto mode normally has nothing pending.
func (f *StreamFilter) Pending() string {
	if f.strict {
		return f.strictBuf
	}
	return f.held
}

// Commit releases buffered strict-mode output after validation succeeded. In
// auto mode it mirrors Flush.
func (f *StreamFilter) Commit() string {
	if !f.hasTools {
		return ""
	}
	if f.strict {
		out := f.strictBuf
		f.strictBuf = ""
		return out
	}
	return f.drain(true)
}

func (f *StreamFilter) drain(final bool) string {
	var out strings.Builder
	for {
		switch f.state {
		case stateTag:
			if idx := strings.Index(f.held, f.closer); idx >= 0 {
				f.held = f.held[idx+len(f.closer):]
				f.state = stateProse
				continue
			}
			if final {
				// A dangling tag at end of stream is a truncated tool
				// attempt, never prose worth emitting.
				f.held = ""
				f.state = stateProse
				continue
			}
			return out.String()
		case stateFence:
			if idx := strings.Index(f.held[f.fenceBodyFrom:], "```"); idx >= 0 {
				end := f.fenceBodyFrom + idx + 3
				body := f.held[f.fenceBodyFrom : f.fenceBodyFrom+idx]
				block := f.held[:end]
				f.held = f.held[end:]
				f.state = stateProse
				if f.isKnownToolBody(body) {
					continue
				}
				out.WriteString(block)
				continue
			}
			if final {
				// An unclosed fence was never confirmed as a tool call, so it
				// is released as ordinary text.
				out.WriteString(f.held)
				f.held = ""
				f.state = stateProse
				continue
			}
			return out.String()
		default:
			if !f.scanProse(&out, final) {
				continue
			}
			return out.String()
		}
	}
}

// scanProse advances the prose state, emitting safe text into out. It returns
// true when the caller should stop, meaning output is complete or a hold was
// entered with no further input available.
func (f *StreamFilter) scanProse(out *strings.Builder, final bool) bool {
	if f.inOpenFence {
		if idx := strings.Index(f.held, "\n```"); idx >= 0 {
			end := idx + 1 + 3
			out.WriteString(f.held[:end])
			f.held = f.held[end:]
			f.inOpenFence = false
			return false
		}
		if at, _ := trailingBacktickPrefix(f.held); at >= 0 && !final {
			out.WriteString(f.held[:at])
			f.held = f.held[at:]
			return true
		}
		out.WriteString(f.held)
		f.held = ""
		f.inOpenFence = false
		return true
	}

	tagAt := strings.IndexByte(f.held, '<')
	fenceAt := strings.Index(f.held, "```")
	partialAt, _ := trailingBacktickPrefix(f.held)

	next := -1
	for _, c := range []int{tagAt, fenceAt, partialAt} {
		if c >= 0 && (next < 0 || c < next) {
			next = c
		}
	}

	if next < 0 {
		out.WriteString(f.held)
		f.held = ""
		return true
	}

	if next == partialAt && next != tagAt && next != fenceAt {
		out.WriteString(f.held[:partialAt])
		f.held = f.held[partialAt:]
		return true
	}

	if next == tagAt {
		rest := f.held[tagAt:]
		switch {
		case strings.HasPrefix(rest, openMuseTag):
			out.WriteString(f.held[:tagAt])
			f.held = rest
			f.closer = closeMuseTag
			f.state = stateTag
			return false
		case strings.HasPrefix(rest, openPlainTag):
			out.WriteString(f.held[:tagAt])
			f.held = rest
			f.closer = closePlainTag
			f.state = stateTag
			return false
		case !final && (isProperTagPrefix(rest, openMuseTag) || isProperTagPrefix(rest, openPlainTag)):
			out.WriteString(f.held[:tagAt])
			f.held = rest
			return true
		default:
			out.WriteString(f.held[:tagAt+1])
			f.held = f.held[tagAt+1:]
			return false
		}
	}

	rest := f.held[fenceAt:]
	after := rest[3:]
	nl := strings.IndexByte(after, '\n')
	if nl < 0 {
		if !final {
			out.WriteString(f.held[:fenceAt])
			f.held = rest
			return true
		}
		out.WriteString(f.held)
		f.held = ""
		return true
	}
	info := strings.ToLower(strings.TrimSpace(after[:nl]))
	bodyFrom := fenceAt + 3 + nl + 1
	bodySoFar := f.held[bodyFrom:]

	candidate := info == "json"
	if info == "" {
		trimmedBody := strings.TrimSpace(bodySoFar)
		candidate = (trimmedBody == "" && !final) || strings.HasPrefix(trimmedBody, "{")
	}
	if !candidate {
		out.WriteString(f.held[:bodyFrom])
		f.held = f.held[bodyFrom:]
		f.inOpenFence = true
		return false
	}

	out.WriteString(f.held[:fenceAt])
	f.held = rest
	f.fenceBodyFrom = 3 + nl + 1
	f.state = stateFence
	return false
}

func (f *StreamFilter) isKnownToolBody(body string) bool {
	repaired, _ := repairJSONBody(body)
	if !json.Valid([]byte(repaired)) {
		return false
	}
	var doc any
	if err := json.Unmarshal([]byte(repaired), &doc); err != nil {
		return false
	}
	for _, item := range flattenDocuments(doc) {
		name, _ := splitCallFields(item)
		lower := strings.ToLower(strings.TrimSpace(name))
		if lower == "" {
			continue
		}
		if f.known[lower] {
			return true
		}
		if target, ok := aliasToCanonical[lower]; ok && f.known[target] {
			return true
		}
	}
	return false
}

// trailingBacktickPrefix reports the start index of a trailing run of one or
// two backticks, which may be the beginning of a ``` fence split across deltas.
func trailingBacktickPrefix(s string) (int, int) {
	end := len(s)
	if end == 0 || s[end-1] != '`' {
		return -1, 0
	}
	i := end
	for i > 0 && s[i-1] == '`' {
		i--
	}
	run := end - i
	if run >= 3 {
		return -1, 0
	}
	return i, run
}

func isProperTagPrefix(s, tag string) bool {
	if len(s) >= len(tag) {
		return false
	}
	return strings.HasPrefix(tag, s)
}
