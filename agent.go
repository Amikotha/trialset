package trialset

import (
	"context"
	"slices"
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

func declares(c Case, name string) bool {
	return slices.ContainsFunc(c.Tools, func(s ToolSpec) bool { return name == s.Name })
}
