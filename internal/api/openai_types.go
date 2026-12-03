package api

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"muse-bridge/internal/config"
	"muse-bridge/internal/session"
	"muse-bridge/internal/tools"
)

type chatCompletionsRequest struct {
	Model             string            `json:"model"`
	Messages          []chatMessage     `json:"messages"`
	Tools             []openAITool      `json:"tools"`
	ToolChoice        json.RawMessage   `json:"tool_choice"`
	ParallelToolCalls *bool             `json:"parallel_tool_calls"`
	Stream            bool              `json:"stream"`
	User              string            `json:"user"`
	Temperature       *float64          `json:"temperature,omitempty"`
	MaxTokens         int               `json:"max_tokens,omitempty"`
}

type chatMessage struct {
	Role       string           `json:"role"`
	Content    json.RawMessage  `json:"content"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	Name       string           `json:"name,omitempty"`
}

type openAITool struct {
	Type        string          `json:"type"`
	Function    *openAIFuncSpec `json:"function,omitempty"`
	Name        string          `json:"name,omitempty"`
	Description string          `json:"description,omitempty"`
	Parameters  map[string]any  `json:"parameters,omitempty"`
}

type openAIFuncSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type openAIToolCall struct {
	Index    *int   `json:"index,omitempty"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type responsesRequest struct {
	Model              string            `json:"model"`
	Instructions       string            `json:"instructions"`
	Input              json.RawMessage   `json:"input"`
	PreviousResponseID string            `json:"previous_response_id"`
	Tools              []openAITool      `json:"tools"`
	ToolChoice         json.RawMessage   `json:"tool_choice"`
	ParallelToolCalls  *bool             `json:"parallel_tool_calls"`
	Stream             bool              `json:"stream"`
	User               string            `json:"user"`
}

type imageAttachment struct {
	Filename string
	Data     []byte
}

type normalizedTextReq struct {
	Scope             string
	Model             string
	Mode              config.ModelSpec
	TopInstructions   string
	Turns             []session.Turn
	Tools             []tools.ToolDef
	ToolChoice        tools.ToolChoice
	ParallelToolCalls bool
	Stream            bool
	Attachments       []imageAttachment
	HasUnparsedImages bool
}

func convHeader(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("X-Session-Id")); v != "" {
		return v
	}
	return strings.TrimSpace(r.Header.Get("X-Conversation-Id"))
}

func normalizeChatRequest(r *http.Request, req chatCompletionsRequest) (normalizedTextReq, error) {
	if len(req.Messages) == 0 {
		return normalizedTextReq{}, fmt.Errorf("messages must not be empty")
	}
	parallel := true
	if req.ParallelToolCalls != nil {
		parallel = *req.ParallelToolCalls
	}
	choice, err := parseToolChoice(req.ToolChoice)
	if err != nil {
		return normalizedTextReq{}, err
	}
	turns := make([]session.Turn, 0, len(req.Messages))
	var attachments []imageAttachment
	hasUnparsed := false

	for _, msg := range req.Messages {
		text, imgs, unparsed, err := extractContent(msg.Content)
		if err != nil {
			return normalizedTextReq{}, err
		}
		attachments = append(attachments, imgs...)
		if unparsed {
			hasUnparsed = true
		}
		role := strings.ToLower(strings.TrimSpace(msg.Role))
		if role == "" {
			role = "user"
		}
		turns = append(turns, session.Turn{
			Role:         role,
			Text:         text,
			ToolCallID:   strings.TrimSpace(msg.ToolCallID),
			ToolCallsRaw: encodeOpenAICallsCanonical(msg.ToolCalls),
		})
	}

	modelName := strings.TrimSpace(req.Model)
	if modelName == "" {
		modelName = "muse-chat"
	}

	return normalizedTextReq{
		Scope:             session.BuildScope(convHeader(r), "", req.User),
		Model:             modelName,
		Mode:              config.ResolveModel(modelName),
		Turns:             turns,
		Tools:             convertTools(req.Tools),
		ToolChoice:        choice,
		ParallelToolCalls: parallel,
		Stream:            req.Stream,
		Attachments:       attachments,
		HasUnparsedImages: hasUnparsed,
	}, nil
}

func extractContent(raw json.RawMessage) (string, []imageAttachment, bool, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", nil, false, nil
	}
	var asStr string
	if err := json.Unmarshal(raw, &asStr); err == nil {
		return asStr, nil, false, nil
	}
	var parts []struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		ImageURL json.RawMessage `json:"image_url"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return "", nil, false, fmt.Errorf("invalid message content")
	}
	var texts []string
	var imgs []imageAttachment
	hasUnparsed := false
	for idx, part := range parts {
		switch strings.ToLower(strings.TrimSpace(part.Type)) {
		case "text", "input_text", "output_text":
			if part.Text != "" {
				texts = append(texts, part.Text)
			}
		case "image_url", "input_image":
			imgURL := decodeImageURLField(part.ImageURL)
			if data, ext, ok := decodeDataURI(imgURL); ok {
				imgs = append(imgs, imageAttachment{
					Filename: fmt.Sprintf("/workspace/input_%d%s", idx, ext),
					Data:     data,
				})
			} else {
				hasUnparsed = true
			}
		}
	}
	return strings.Join(texts, "\n"), imgs, hasUnparsed, nil
}

func decodeImageURLField(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var obj struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		return obj.URL
	}
	return ""
}

func decodeDataURI(u string) ([]byte, string, bool) {
	if !strings.HasPrefix(u, "data:") {
		return nil, "", false
	}
	header, payload, ok := strings.Cut(u, ",")
	if !ok || !strings.Contains(header, ";base64") {
		return nil, "", false
	}
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return nil, "", false
	}
	ext := ".png"
	if strings.Contains(header, "jpeg") || strings.Contains(header, "jpg") {
		ext = ".jpg"
	} else if strings.Contains(header, "webp") {
		ext = ".webp"
	}
	return data, ext, true
}

func convertTools(in []openAITool) []tools.ToolDef {
	out := make([]tools.ToolDef, 0, len(in))
	for _, t := range in {
		if t.Function != nil && strings.TrimSpace(t.Function.Name) != "" {
			out = append(out, tools.ToolDef{
				Name:        t.Function.Name,
				Description: t.Function.Description,
				Parameters:  t.Function.Parameters,
			})
			continue
		}
		if strings.TrimSpace(t.Name) != "" {
			out = append(out, tools.ToolDef{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.Parameters,
			})
		}
	}
	return out
}

func parseToolChoice(raw json.RawMessage) (tools.ToolChoice, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return tools.ToolChoice{Mode: tools.ChoiceAuto}, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "", "auto":
			return tools.ToolChoice{Mode: tools.ChoiceAuto}, nil
		case "none":
			return tools.ToolChoice{Mode: tools.ChoiceNone}, nil
		case "required":
			return tools.ToolChoice{Mode: tools.ChoiceRequired}, nil
		default:
			return tools.ToolChoice{}, fmt.Errorf("unsupported tool_choice %q", s)
		}
	}
	var obj struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		Function *struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return tools.ToolChoice{}, fmt.Errorf("invalid tool_choice")
	}
	name := strings.TrimSpace(obj.Name)
	if obj.Function != nil && strings.TrimSpace(obj.Function.Name) != "" {
		name = strings.TrimSpace(obj.Function.Name)
	}
	if name == "" {
		return tools.ToolChoice{}, fmt.Errorf("tool_choice function object requires name")
	}
	return tools.ToolChoice{Mode: tools.ChoiceFunction, ForcedName: name}, nil
}

type canonicalToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

func compactJSONString(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "{}"
	}
	var v any
	if err := json.Unmarshal([]byte(trimmed), &v); err != nil {
		return trimmed
	}
	b, err := json.Marshal(v)
	if err != nil {
		return trimmed
	}
	return string(b)
}

func encodeToolCallsCanonical(calls []tools.ToolCall) string {
	if len(calls) == 0 {
		return ""
	}
	out := make([]canonicalToolCall, len(calls))
	for i, c := range calls {
		out[i] = canonicalToolCall{
			ID:        c.ID,
			Name:      c.Name,
			Arguments: compactJSONString(c.Arguments),
		}
	}
	b, _ := json.Marshal(out)
	return string(b)
}

func encodeOpenAICallsCanonical(calls []openAIToolCall) string {
	if len(calls) == 0 {
		return ""
	}
	out := make([]canonicalToolCall, len(calls))
	for i, c := range calls {
		out[i] = canonicalToolCall{
			ID:        c.ID,
			Name:      c.Function.Name,
			Arguments: compactJSONString(c.Function.Arguments),
		}
	}
	b, _ := json.Marshal(out)
	return string(b)
}

func knownToolNames(defs []tools.ToolDef) []string {
	out := make([]string, len(defs))
	for i, d := range defs {
		out[i] = d.Name
	}
	return out
}

func toToolNames(calls []tools.ToolCall) []string {
	out := make([]string, len(calls))
	for i, c := range calls {
		out[i] = c.Name
	}
	return out
}

func toOpenAIToolCalls(calls []tools.ToolCall) []openAIToolCall {
	out := make([]openAIToolCall, len(calls))
	for i, c := range calls {
		var tc openAIToolCall
		tc.ID = c.ID
		tc.Type = "function"
		tc.Function.Name = c.Name
		tc.Function.Arguments = c.Arguments
		out[i] = tc
	}
	return out
}
