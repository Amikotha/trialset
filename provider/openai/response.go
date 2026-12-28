package openai

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/shanthropic/trialset"
)

var identifier = regexp.MustCompile(`^[a-zA-Z0-9_./:-]{1,256}$`)

// Only consume fields that affect the outcome. Extra provider metadata is
// expected; json/v2 still checks the entire document for malformed JSON.
type completion struct {
	Model   string    `json:"model"`
	Error   *struct{} `json:"error"`
	Choices [1]struct {
		Index   *int64 `json:"index"`
		Finish  string `json:"finish_reason"`
		Message struct {
			Role         string         `json:"role"`
			Content      *string        `json:"content"`
			Refusal      string         `json:"refusal"`
			ToolCalls    jsontext.Value `json:"tool_calls"`
			FunctionCall *struct{}      `json:"function_call"`
			Audio        *struct{}      `json:"audio"`
		} `json:"message"`
	} `json:"choices"`
	Usage usage `json:"usage"`
}

type usage struct {
	Input  *int64 `json:"prompt_tokens"`
	Output *int64 `json:"completion_tokens"`
	Total  *int64 `json:"total_tokens"`
}

func (p *Provider) decode(body []byte, id string, chat *chatRequest) trialset.Outcome {
	out := trialset.Outcome{Kind: trialset.Quarantined, Code: "malformed", RequestID: id}
	var c completion
	if err := json.Unmarshal(body, &c); err != nil || c.Error != nil {
		return out
	}
	out.InputTokens, out.OutputTokens, out.TotalTokens = c.Usage.Input, c.Usage.Output, c.Usage.Total
	if !out.ValidUsage() {
		out.Code = "invalid_usage"
		return out
	}
	if c.Model != p.profile.ExpectedModel() || p.hasKey(c.Model) {
		out.Code = "model_mismatch"
		if identifier.MatchString(c.Model) && !p.hasKey(c.Model) {
			out.ServedModel = c.Model
		}
		return out
	}
	out.ServedModel = c.Model
	choice := c.Choices[0]
	m := choice.Message
	if choice.Index == nil || *choice.Index != 0 || m.Role != "assistant" {
		return out
	}
	if m.FunctionCall != nil || m.Audio != nil {
		out.Code = "unsupported_output"
		return out
	}
	calls, code := chat.decodeCalls(m.ToolCalls, choice.Finish)
	if code != "" {
		out.Code = code
		return out
	}
	switch choice.Finish {
	case "tool_calls":
		if len(chat.names) == 0 {
			out.Code = "unsupported_finish"
			return out
		}
		if len(calls) == 0 || m.Refusal != "" {
			return out
		}
	case "stop":
		if m.Content == nil && m.Refusal == "" {
			return out
		}
	case "content_filter", "length": // A valid stop can have no visible text.
	default:
		out.Code = "unsupported_finish"
		return out
	}
	if p.hasKey(m.Refusal) || m.Content != nil && p.hasKey(*m.Content) {
		out.Code = "credential_echo"
		return out
	}
	out.Kind, out.Code = trialset.Accepted, ""
	out.ToolCalls = calls
	out.Finish, out.Refusal = choice.Finish, m.Refusal
	if m.Content != nil {
		out.Text = *m.Content
	}
	return out
}

// The envelope already validated the raw JSON. Decode one call at a time so
// even a large array of tiny invalid calls cannot allocate an unbounded slice.
func (chat *chatRequest) decodeCalls(raw jsontext.Value, finish string) ([]trialset.ToolCall, string) {
	if len(raw) == 0 || raw.Kind() == 'n' {
		return nil, ""
	}
	d := jsontext.NewDecoder(bytes.NewReader(raw))
	if start, err := d.ReadToken(); err != nil || start.Kind() != '[' {
		return nil, "malformed"
	}
	var calls []trialset.ToolCall
	for d.PeekKind() != ']' {
		if finish != "tool_calls" || len(chat.names) == 0 {
			return nil, "unsupported_output"
		}
		var call struct {
			ID       string `json:"id"`
			Type     string `json:"type"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		}
		if len(calls) >= maxCalls || json.UnmarshalDecode(d, &call) != nil || call.Type != "function" {
			return nil, "invalid_tool_call"
		}
		c := trialset.ToolCall{ID: call.ID, Name: call.Function.Name, Arguments: call.Function.Arguments}
		if code := chat.checkCall(c); code != "" {
			return nil, code
		}
		calls = append(calls, c)
	}
	return calls, ""
}

func classify(res *http.Response) (trialset.Kind, string) {
	status := res.StatusCode
	code := "http_" + strconv.Itoa(status)
	if status >= 200 && status < 300 && status != http.StatusAccepted {
		return trialset.Quarantined, code
	}
	if status < 400 || status >= 500 {
		return trialset.Unknown, code
	}
	// For HTTP errors the SDK restores the body after reading it. Use only
	// recognized error identifiers; never export provider diagnostics.
	var envelope struct {
		Error struct {
			Code string `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
		Choices *[]struct{} `json:"choices"`
		Usage   *struct{}   `json:"usage"`
	}
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return trialset.Unknown, code
	}
	// A malformed envelope can hide choices or usage after a bad error field.
	// Keep status-only rejection for plain text and empty responses.
	if bytes.ContainsAny(body, "{[") {
		if json.Unmarshal(body, &envelope) != nil || envelope.Choices != nil || envelope.Usage != nil {
			return trialset.Unknown, code
		}
		e := envelope.Error
		if billing(e.Code) || billing(e.Type) {
			return trialset.Rejected, "billing"
		}
		if status == 429 && (rateLimit(e.Code) || e.Code == "" && rateLimit(e.Type)) {
			return trialset.Limited, "rate_limit"
		}
	}
	switch status {
	case 402:
		return trialset.Rejected, "billing"
	case 400, 401, 403, 404, 405, 413, 415, 422:
		return trialset.Rejected, code
	}
	return trialset.Unknown, code
}

func billing(s string) bool {
	switch s {
	case "insufficient_quota", "billing_hard_limit_reached", "billing_not_active", "insufficient_credits":
		return true
	}
	return false
}

func rateLimit(s string) bool {
	return s == "rate_limit_exceeded" || s == "rate_limit" || s == "rate_limit_error"
}

func retryAfter(headers http.Header, now time.Time) time.Duration {
	// Match the SDK's preference for milliseconds over fractional seconds.
	for _, h := range []struct {
		name string
		unit time.Duration
	}{{"Retry-After-Ms", time.Millisecond}, {"Retry-After", time.Second}} {
		value := strings.TrimSpace(headers.Get(h.name))
		if value == "" || strings.HasPrefix(value, "-") || strings.ContainsAny(value, "_xX") {
			continue
		}
		n, err := strconv.ParseFloat(value, 64)
		if errors.Is(err, strconv.ErrRange) {
			return math.MaxInt64
		}
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			continue
		}
		ns := n * float64(h.unit)
		if ns >= math.MaxInt64 {
			return math.MaxInt64
		}
		return time.Duration(ns)
	}
	if t, err := http.ParseTime(strings.TrimSpace(headers.Get("Retry-After"))); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}
