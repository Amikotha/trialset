package openai

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	sdk "github.com/openai/openai-go/v4"
	"github.com/shanthropic/trialset"
)

var functionName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// Match the coordinator's per-turn and per-call limits.
const (
	maxCalls         = 32
	maxArgumentBytes = 1 << 20
)

// Track declarations and call IDs across both history and the new response.
type chatRequest struct {
	params sdk.ChatCompletionNewParams
	names  map[string]bool
	ids    map[string]bool
	hasKey func(string) bool
}

func (p *Provider) prepare(r trialset.Request) *chatRequest {
	f := p.profile
	if r.Model != f.Model || r.MaxOutput != f.MaxOutput || (r.Temperature == nil) != (f.Temperature == nil) ||
		r.Temperature != nil && *r.Temperature != *f.Temperature {
		return nil
	}
	chat := &chatRequest{
		params: sdk.ChatCompletionNewParams{Model: r.Model, MaxCompletionTokens: sdk.Int(r.MaxOutput)},
		names:  make(map[string]bool),
		ids:    make(map[string]bool),
		hasKey: p.hasKey,
	}
	if r.Temperature != nil {
		chat.params.Temperature = sdk.Float(*r.Temperature)
	}
	for _, tool := range r.Tools {
		// Keep schema numbers exact, including integers beyond float64 precision.
		var schema map[string]jsontext.Value
		if !functionName.MatchString(tool.Name) || chat.names[tool.Name] || !utf8.ValidString(tool.Description) ||
			json.Unmarshal([]byte(tool.Parameters), &schema) != nil || schema == nil {
			return nil
		}
		chat.names[tool.Name] = true
		params := make(sdk.FunctionParameters, len(schema))
		for k, v := range schema {
			params[k] = v
		}
		chat.params.Tools = append(chat.params.Tools, sdk.ChatCompletionFunctionTool(sdk.FunctionDefinitionParam{
			Name: tool.Name, Description: sdk.String(tool.Description), Parameters: params,
		}))
	}
	if !chat.history(r.Messages) {
		return nil
	}
	return chat
}

func (chat *chatRequest) history(messages []trialset.Message) bool {
	next := "user"
	pending := make(map[string]bool)
	for i, m := range messages {
		if !utf8.ValidString(m.Content) || m.Role != "assistant" && m.ToolCalls != nil || m.Role != "tool" && m.ToolCallID != "" {
			return false
		}
		var msg sdk.ChatCompletionMessageParamUnion
		switch m.Role {
		case "system":
			if i != 0 || m.Content == "" {
				return false
			}
			msg = sdk.SystemMessage(m.Content)
		case "user":
			if next != "user" || m.Content == "" {
				return false
			}
			msg = sdk.UserMessage(m.Content)
			next = "assistant"
		case "assistant":
			if next != "assistant" || len(m.ToolCalls) > maxCalls {
				return false
			}
			msg = sdk.AssistantMessage(m.Content)
			next = "user"
			for _, c := range m.ToolCalls {
				if chat.checkCall(c) != "" {
					return false
				}
				pending[c.ID] = true
				next = "tool"
				msg.OfAssistant.ToolCalls = append(msg.OfAssistant.ToolCalls, sdk.ChatCompletionMessageToolCallUnionParam{
					OfFunction: &sdk.ChatCompletionMessageFunctionToolCallParam{
						ID: c.ID, Function: sdk.ChatCompletionMessageFunctionToolCallFunctionParam{Name: c.Name, Arguments: c.Arguments},
					},
				})
			}
		case "tool":
			if !pending[m.ToolCallID] {
				return false
			}
			delete(pending, m.ToolCallID)
			msg = sdk.ToolMessage(m.Content, m.ToolCallID)
			if len(pending) == 0 {
				next = "assistant"
			}
		default:
			return false
		}
		chat.params.Messages = append(chat.params.Messages, msg)
	}
	return next == "assistant"
}

func (chat *chatRequest) checkCall(c trialset.ToolCall) string {
	if chat.hasKey(c.ID) || chat.hasKey(c.Name) || chat.hasKey(c.Arguments) {
		return "credential_echo"
	}
	if !identifier.MatchString(c.ID) || chat.ids[c.ID] || !chat.names[c.Name] || len(c.Arguments) > maxArgumentBytes {
		return "invalid_tool_call"
	}
	// Check the decoded strings too: JSON escapes can hide a credential.
	d := jsontext.NewDecoder(strings.NewReader(c.Arguments))
	if d.PeekKind() != '{' {
		return "invalid_tool_call"
	}
	for {
		token, err := d.ReadToken()
		if err != nil {
			return "invalid_tool_call"
		}
		if token.Kind() == '"' && chat.hasKey(token.String()) {
			return "credential_echo"
		}
		if d.StackDepth() == 0 {
			break
		}
	}
	if _, err := d.ReadToken(); err != io.EOF {
		return "invalid_tool_call"
	}
	chat.ids[c.ID] = true
	return ""
}
