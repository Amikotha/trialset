package trialset

import (
	"context"
	"encoding/json/v2"
	"errors"
	"math"
	"slices"
	"unicode/utf8"
)

// Tool is trusted application code. It must validate its arguments, be safe for
// concurrent use, honor cancellation and avoid irreversible side effects. Only
// tools whose entire Spec matches the case can run. Errors are never sent verbatim.
type Tool struct {
	Spec ToolSpec
	Call func(context.Context, string) (string, error)
}

// Agent controls a dialogue after each ordinary assistant answer. Next returns
// a new user message, or an empty string to finish. Tool calls are managed by
// the runner. All generation must go through the runner to be metered.
type Agent struct {
	Revision string
	Next     func(context.Context, AgentState) (string, error)
}

// AgentState is a detached transcript including the most recent assistant reply.
type AgentState struct {
	Job      Job
	Messages []Message
	Output   Outcome
	Turn     int
}

func copyMessages(ms []Message) []Message {
	ms = slices.Clone(ms)
	for i := range ms {
		ms[i].ToolCalls = slices.Clone(ms[i].ToolCalls)
	}
	return ms
}

func clonePtr[T any](v *T) *T {
	if v == nil {
		return nil
	}
	return new(*v)
}

func cloneOutcome(o Outcome) Outcome {
	o.Submission = clonePtr(o.Submission)
	o.InputTokens = clonePtr(o.InputTokens)
	o.OutputTokens = clonePtr(o.OutputTokens)
	o.TotalTokens = clonePtr(o.TotalTokens)
	o.ToolCalls = slices.Clone(o.ToolCalls)
	if o.Next != nil {
		o.Next = &Continuation{Messages: copyMessages(o.Next.Messages)}
	}
	return o
}

// CloneEvidence detaches pointers and slices, including every tool exchange.
func CloneEvidence(e Evidence) Evidence {
	e.Cost = clonePtr(e.Cost)
	if e.Outcome != nil {
		e.Outcome = new(cloneOutcome(*e.Outcome))
	}
	e.Turns = slices.Clone(e.Turns)
	for i, t := range e.Turns {
		e.Turns[i].Cost = clonePtr(t.Cost)
		e.Turns[i].Outcome = cloneOutcome(t.Outcome)
	}
	return e
}

func assistant(o Outcome) Message {
	return Message{Role: "assistant", Content: o.Text, ToolCalls: slices.Clone(o.ToolCalls)}
}

// Transcript reconstructs the messages visible to the model, plus the final
// answer if present. The original messages are kept separate from new turns.
func Transcript(c Case, e Evidence) []Message {
	ms := copyMessages(c.Messages)
	for _, t := range e.Turns {
		ms = append(ms, assistant(t.Outcome))
		if t.Outcome.Next != nil {
			ms = append(ms, copyMessages(t.Outcome.Next.Messages)...)
		}
	}
	if o := e.Outcome; o != nil && o.Kind == Accepted {
		ms = append(ms, assistant(*o))
		if o.Submission != nil && len(o.ToolCalls) == 1 {
			ms = append(ms, Message{Role: "tool", ToolCallID: o.ToolCalls[0].ID, Content: *o.Submission})
		}
	}
	return ms
}

func turnRequest(p Profile, c Case, turns []Turn) Request {
	req := renderRequest(p, nil)
	req.Messages = Transcript(c, Evidence{Turns: turns})
	req.Tools = slices.Clone(c.Tools)
	return req
}

// Each outcome commits to its predecessor, excluding mutable settlement data.
func traceDigest(turns []Turn) (string, error) {
	if len(turns) == 0 {
		return "", nil
	}
	t := turns[len(turns)-1]
	t.Cost = nil
	return planDigest(t)
}

func declares(c Case, name string) bool {
	return slices.ContainsFunc(c.Tools, func(s ToolSpec) bool { return name == s.Name })
}

func requiredPrompt(c Case, sent int) string {
	if declares(c, "submit") {
		return "Use the submit tool to provide your final answer."
	}
	if sent < len(c.FollowUps) {
		return c.FollowUps[sent]
	}
	return ""
}

func scriptInterrupted(c Case, o Outcome) bool {
	return len(c.FollowUps) > 0 && (o.Refusal != "" || o.Finish != "stop")
}

// Check the same deterministic contract during generation and offline replay.
func validSubmission(call ToolCall, answer string) bool {
	want, err := BuiltinTools()["submit"].Call(context.Background(), call.Arguments)
	return err == nil && want == answer
}

func validCalls(c Case, o Outcome) bool {
	if o.Finish == "submit" || o.Submission != nil {
		return o.Kind == Accepted && o.Finish == "submit" && o.Submission != nil && o.Refusal == "" && o.Limit == "" &&
			len(o.ToolCalls) == 1 && o.ToolCalls[0].Name == "submit" && declares(c, "submit") &&
			validLabel(o.ToolCalls[0].ID) && validSubmission(o.ToolCalls[0], *o.Submission)
	}
	if len(o.ToolCalls) == 0 {
		return o.Finish != "tool_calls"
	}
	if len(o.ToolCalls) > 32 || o.Finish != "tool_calls" || o.Refusal != "" {
		return false
	}
	seen := map[string]bool{}
	for _, call := range o.ToolCalls {
		if !validLabel(call.ID) || seen[call.ID] || !declares(c, call.Name) || len(call.Arguments) > maxLineBytes {
			return false
		}
		var args map[string]any
		if json.Unmarshal([]byte(call.Arguments), &args) != nil || args == nil {
			return false
		}
		seen[call.ID] = true
	}
	return true
}

func repeatedCall(turns []Turn, o Outcome) bool {
	for _, call := range o.ToolCalls {
		for _, turn := range turns {
			for _, prev := range turn.Outcome.ToolCalls {
				if call.ID == prev.ID {
					return true
				}
			}
		}
	}
	return false
}

const (
	maxToolReply = 64 << 10
	submitError  = "Tool error: submit requires a single valid answer."
)

func validContinuation(c Case, o Outcome, sent int) bool {
	if o.Kind != Continued || o.Next == nil || o.Limit != "" || o.Refusal != "" || !validCalls(c, o) {
		return false
	}
	ms := o.Next.Messages
	if len(o.ToolCalls) == 0 {
		if o.Finish != "stop" || len(ms) != 1 {
			return false
		}
		m := ms[0]
		return m.Role == "user" && m.ToolCallID == "" && len(m.ToolCalls) == 0 &&
			m.Content != "" && len(m.Content) <= maxLineBytes && utf8.ValidString(m.Content) &&
			(c.Agent != "" || m.Content == requiredPrompt(c, sent))
	}
	if len(ms) != len(o.ToolCalls) {
		return false
	}
	for j, m := range ms {
		call := o.ToolCalls[j]
		if m.Role != "tool" || m.ToolCallID != call.ID || len(m.ToolCalls) != 0 || len(m.Content) > maxToolReply ||
			!utf8.ValidString(m.Content) || call.Name == "submit" && m.Content != submitError {
			return false
		}
	}
	return true
}

// ValidateTrace checks turn order, linkage, tool replies and the final chain
// digest. A pending continuation can be the latest attempt in the ledger.
func ValidateTrace(e Evidence, c Case) error {
	bad := errors.New("invalid conversation trace")
	if len(e.Turns) >= max(1, e.Job.TurnLimit) {
		return bad
	}
	prior, sent := 0, 0
	for i, t := range e.Turns {
		o := t.Outcome
		d, err := traceDigest(e.Turns[:i])
		if err != nil || o.TraceDigest != d || t.Attempt <= prior || t.Attempt-prior > MaxAttempts || t.Attempt > e.Attempt || !validContinuation(c, o, sent) || repeatedCall(e.Turns[:i], o) {
			return bad
		}
		if len(o.ToolCalls) == 0 {
			sent++
		}
		prior = t.Attempt
	}
	tries := e.Attempt - prior
	if tries < 0 || tries > MaxAttempts || e.State == Pending && tries == MaxAttempts {
		return bad
	}
	if o := e.Outcome; o != nil {
		if o.Kind != Continued && tries == 0 {
			return bad
		}
		switch o.Kind {
		case Continued:
			if prior == 0 || prior != e.Attempt {
				return bad
			}
			d, err := traceDigest(e.Turns)
			latest, err2 := traceDigest([]Turn{{Attempt: prior, Outcome: *o}})
			if err != nil || err2 != nil || d != latest {
				return bad
			}
		case Accepted:
			d, err := traceDigest(e.Turns)
			if err != nil || o.TraceDigest != d || o.Next != nil || !validCalls(c, *o) || repeatedCall(e.Turns, *o) || e.State == Pending {
				return bad
			}
			if o.Limit == "" && o.Submission == nil &&
				(len(o.ToolCalls) != 0 || requiredPrompt(c, sent) != "" || scriptInterrupted(c, *o)) {
				return bad
			}
		}
	}
	return nil
}

func addUsage(total, v int64) int64 {
	if v < 0 || total > math.MaxInt64-v {
		return math.MaxInt64
	}
	return total + v
}

func sampleLimit(c Case, p Profile, turns []Turn, o Outcome) string {
	price := c.CostLimit > 0 && p.Protocol != Echo
	if !price && c.TokenLimit == 0 {
		return ""
	}
	var cost, tokens int64
	for i := 0; i <= len(turns); i++ {
		x := o
		if i < len(turns) {
			x = turns[i].Outcome
		}
		if !price && x.TotalTokens != nil && *x.TotalTokens > 0 {
			tokens = addUsage(tokens, *x.TotalTokens)
			continue
		}
		if x.InputTokens == nil || x.OutputTokens == nil || (*x.InputTokens == 0 && *x.OutputTokens == 0) {
			return "unmetered"
		}
		tokens = addUsage(addUsage(tokens, *x.InputTokens), *x.OutputTokens)
		if price {
			amount, err := p.Cost(*x.InputTokens, *x.OutputTokens)
			if err != nil {
				return "unmetered"
			}
			cost = addUsage(cost, amount)
		}
	}
	if c.TokenLimit > 0 && tokens >= c.TokenLimit {
		return "tokens"
	}
	if c.CostLimit > 0 && cost >= c.CostLimit {
		return "cost"
	}
	return ""
}
