// Package echo provides an offline test double with no credentials or network.
package echo

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strconv"

	"github.com/shanthropic/trialset"
)

// Provider echoes the latest user or tool message and supports explicit JSON
// requests for declared tools. It does not simulate tokens.
type Provider struct{}

// CheckProfile limits this offline provider to echo profiles.
func (Provider) CheckProfile(p trialset.Profile) error {
	if p.Protocol != trialset.Echo {
		return errors.New("echo: incompatible protocol")
	}
	return nil
}

func (Provider) Generate(ctx context.Context, req trialset.Request) trialset.Outcome {
	if ctx.Err() != nil {
		return trialset.Outcome{Kind: trialset.NotSent, Code: "canceled"}
	}
	invalid := trialset.Outcome{Kind: trialset.Rejected, Code: "invalid_prompt"}
	if len(req.Messages) == 0 {
		return invalid
	}
	last := req.Messages[len(req.Messages)-1]
	if last.Role != "user" && !(last.Role == "tool" && len(req.Tools) > 0) {
		return invalid
	}
	out := trialset.Outcome{Kind: trialset.Accepted, ServedModel: req.Model, Text: last.Content, Finish: "stop"}
	if last.Role == "tool" || len(req.Tools) == 0 {
		return out
	}
	var prompt struct {
		Call      string         `json:"call"`
		Arguments jsontext.Value `json:"arguments"`
	}
	if json.Unmarshal([]byte(last.Content), &prompt, json.RejectUnknownMembers(true)) != nil || prompt.Arguments.Kind() != '{' {
		return out
	}
	for _, tool := range req.Tools {
		if prompt.Call == tool.Name && tool.Name != "" {
			out.Text, out.Finish = "", "tool_calls"
			out.ToolCalls = []trialset.ToolCall{{ID: "echo_" + strconv.Itoa(len(req.Messages)), Name: tool.Name, Arguments: string(prompt.Arguments)}}
			break
		}
	}
	return out
}
