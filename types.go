// Package trialset plans and records reproducible model and agent evaluations.
// Generation is separate from scoring. Treat plans, stores and exports as private.
package trialset

import (
	"context"
	"math"
	"time"
)

const (
	Schema      = "trialset/v1"
	Echo        = "echo/v1"
	Chat        = "openai-chat/v1"
	MaxAttempts = 3
	MaxTurns    = 64
)

// Message is a conversation entry. Its text is never normalized.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

// ToolSpec pins a trusted local tool. Parameters is a JSON Schema object encoded as a string.
type ToolSpec struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Parameters  string `json:"parameters"`
	Revision    string `json:"revision"`
}

// ToolCall is a model's request for a named tool with JSON arguments.
type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Continuation contains the new tool replies or follow-up user message.
type Continuation struct {
	Messages []Message `json:"messages"`
}

// Turn is one committed intermediate generation. The final answer lives on Evidence.
type Turn struct {
	Attempt int     `json:"attempt"`
	Outcome Outcome `json:"outcome"`
	Cost    *int64  `json:"cost"`
}

// Case holds the rendered prompt shared by all profiles in a plan.
type Case struct {
	ID            string     `json:"case_id"`
	Group         string     `json:"group_id,omitempty"`
	Variant       string     `json:"variant,omitempty"`
	Messages      []Message  `json:"messages"`
	FollowUps     []string   `json:"follow_ups,omitempty"`
	Tools         []ToolSpec `json:"tools,omitempty"`
	MaxTurns      int        `json:"max_turns,omitzero"`
	TokenLimit    int64      `json:"token_limit,omitzero"`
	CostLimit     int64      `json:"cost_limit,omitzero"`
	Agent         string     `json:"agent,omitempty"`
	AgentRevision string     `json:"agent_revision,omitempty"`
}

// Request contains only provider-visible generation settings and messages.
type Request struct {
	Model       string     `json:"model"`
	Messages    []Message  `json:"messages"`
	MaxOutput   int64      `json:"max_output"`
	Temperature *float64   `json:"temperature,omitzero"`
	Tools       []ToolSpec `json:"tools,omitempty"`
}

// Profile pins adapter semantics, account and pool. All prices and caps are
// integer billionths of Currency. InputBound must cover every prompt including framing.
type Profile struct {
	ID           string   `json:"id"`
	Revision     string   `json:"revision"`
	Protocol     string   `json:"protocol"`
	EndpointHash string   `json:"endpoint_hash,omitempty"`
	Model        string   `json:"model"`
	ServedModel  string   `json:"served_model,omitempty"`
	MaxOutput    int64    `json:"max_output"`
	Temperature  *float64 `json:"temperature,omitzero"`
	Account      string   `json:"account"`
	Currency     string   `json:"currency"`
	Cap          int64    `json:"cap"`
	InputBound   int64    `json:"input_bound"`
	InputPrice   int64    `json:"input_price"`
	OutputPrice  int64    `json:"output_price"`
	Fee          int64    `json:"fee"`
	Pool         string   `json:"pool"`
	Concurrency  int      `json:"concurrency"`
	RPM          int64    `json:"rpm"`
	TPM          int64    `json:"tpm"`
	LimitMode    string   `json:"limit_mode,omitempty"`
	TokenLimit   int64    `json:"token_limit,omitzero"`
}

// Config defines a versioned experiment and its ordered model profiles.
type Config struct {
	Schema     string    `json:"schema"`
	Experiment string    `json:"experiment"`
	Revision   string    `json:"revision"`
	Repeats    int       `json:"repeats"`
	Profiles   []Profile `json:"profiles"`
}

// Manifest is the immutable result of Plan. Use a new revision to extend it.
type Manifest struct {
	ID     string `json:"id"`
	Config Config `json:"config"`
	Cases  []Case `json:"cases"`
	Jobs   []Job  `json:"jobs"`
}

// Job identifies one generation. Reserve is the maximum estimated cost of one attempt.
type Job struct {
	ID        string `json:"job_id"`
	CaseID    string `json:"case_id"`
	ProfileID string `json:"profile_id"`
	Repeat    int    `json:"repeat"`
	Digest    string `json:"request_digest"`
	Reserve   int64  `json:"reserve"`
	TurnLimit int    `json:"turn_limit,omitzero"`
}

// Provider implementations must respect cancellation, be safe for concurrent
// use and perform at most one generation per invocation. Built-in providers
// implement CheckProfile(Profile) error so Run can reject incorrect bindings.
// Callers are responsible for correct binding of custom providers without it.
type Provider interface {
	Generate(context.Context, Request) Outcome
}

// Kind distinguishes a returned answer from a rejection or ambiguous invocation.
type Kind string

const (
	Accepted    Kind = "accepted"
	Continued   Kind = "continued"   // valid intermediate answer, saved with follow-up messages
	NotSent     Kind = "not_sent"    // canceled locally before provider invocation
	Limited     Kind = "limited"     // confirmed rate rejection without generation
	Rejected    Kind = "rejected"    // permanent rejection without generation
	Unknown     Kind = "unknown"     // generation or billing uncertain
	Quarantined Kind = "quarantined" // unusable provider result
)

// Outcome contains only sanitized provider data. Missing token counts are nil.
type Outcome struct {
	Kind         Kind          `json:"kind"`
	Code         string        `json:"code,omitempty"`
	RequestID    string        `json:"request_id,omitempty"`
	ServedModel  string        `json:"served_model,omitempty"`
	Text         string        `json:"text"`
	Finish       string        `json:"finish,omitempty"`
	Refusal      string        `json:"refusal,omitempty"`
	InputTokens  *int64        `json:"input_tokens,omitzero"`
	OutputTokens *int64        `json:"output_tokens,omitzero"`
	TotalTokens  *int64        `json:"total_tokens,omitzero"`
	RetryAfter   time.Duration `json:"-"`
	ToolCalls    []ToolCall    `json:"tool_calls,omitempty"`
	Next         *Continuation `json:"next,omitzero"`
	TraceDigest  string        `json:"trace_digest,omitempty"`
	Limit        string        `json:"limit,omitempty"`
	Submission   *string       `json:"submission,omitzero"`
}

// Answer returns an explicit submission when present. Text always records the
// assistant's original content, even when the task requires a submission.
func (o Outcome) Answer() string {
	if o.Submission != nil {
		return *o.Submission
	}
	return o.Text
}

// HasResponse reports evidence incompatible with a confirmed non-generation.
// A served model ID or request ID by itself does not imply generation.
func (o Outcome) HasResponse() bool {
	return o.Text != "" || o.Finish != "" || o.Refusal != "" || len(o.ToolCalls) != 0 || o.Submission != nil || o.Next != nil
}

// ValidUsage checks the reported counters for contradictions. Missing or
// zero-only usage can still require reconciliation.
func (o Outcome) ValidUsage() bool {
	i, out, total := o.InputTokens, o.OutputTokens, o.TotalTokens
	for _, n := range []*int64{i, out, total} {
		if n != nil && (*n < 0 || total != nil && *n > *total) {
			return false
		}
	}
	return i == nil || out == nil || *i <= math.MaxInt64-*out && (total == nil || *total == *i+*out)
}

// State describes a job's current eligibility independently of its last outcome.
type State string

const (
	Pending  State = "pending"
	Running  State = "running"
	Complete State = "complete"
	Blocked  State = "blocked"
)

// Evidence describes a planned job even when no answer is available.
type Evidence struct {
	Schema     string    `json:"schema"`
	Job        Job       `json:"job"`
	State      State     `json:"state"`
	Attempt    int       `json:"attempt"`
	Started    time.Time `json:"started,omitzero"`
	Ended      time.Time `json:"ended,omitzero"`
	Outcome    *Outcome  `json:"outcome,omitzero"`
	ResponseID string    `json:"response_id,omitempty"`
	Cost       *int64    `json:"cost"`
	Turns      []Turn    `json:"turns,omitempty"`
}

// Resolution reconciles an outstanding reservation. Retry also requires
// explicit confirmation that the attempt did not generate a response.
type Resolution struct {
	JobID        string `json:"job_id"`
	Attempt      int    `json:"attempt"`
	Cost         *int64 `json:"cost"`
	Reason       string `json:"reason"`
	Evidence     string `json:"evidence"`
	NoGeneration bool   `json:"no_generation"`
	Retry        bool   `json:"retry"`
	Tokens       *int64 `json:"tokens,omitzero"`
}

// Key associates a private reference and scorer with a case. A nil reference is invalid.
type Key struct {
	CaseID    string  `json:"case_id"`
	Revision  string  `json:"revision"`
	Scorer    string  `json:"scorer"`
	Reference *string `json:"reference"`
}

// Scorer is a trusted offline function. An error leaves the answer ungraded.
type Scorer func(context.Context, Evidence, string) (Result, error)

// Result is a scorer's finite numeric decision and optional supporting details.
type Result struct {
	Score     float64 `json:"score"`
	Extracted string  `json:"extracted,omitempty"`
	Reason    string  `json:"reason,omitempty"`
}

// Grade binds one scoring decision to a response and the key and rule revisions.
// A nil Score denotes an ungraded result; zero is a real grade.
type Grade struct {
	Schema      string   `json:"schema"`
	ResponseID  string   `json:"response_id"`
	Scorer      string   `json:"scorer"`
	KeyRevision string   `json:"key_revision"`
	KeyDigest   string   `json:"key_digest"`
	Revision    string   `json:"revision"`
	Status      string   `json:"status"`
	Score       *float64 `json:"score"`
	Extracted   string   `json:"extracted,omitempty"`
	Reason      string   `json:"reason,omitempty"`
}

// Claim is a durable dispatch reservation when Attempt is positive. Otherwise
// Reason describes the blocker and Until indicates when to try again, if known.
type Claim struct {
	Attempt int
	Try     int
	Reason  string
	Until   time.Time
}

// Balance reports all settled charges and outstanding reservations for one account.
type Balance struct {
	Account    string `json:"account"`
	Currency   string `json:"currency"`
	Cap        int64  `json:"cap"`
	Settled    int64  `json:"settled"`
	Held       int64  `json:"held"`
	Paused     bool   `json:"paused"`
	Tokens     int64  `json:"tokens"`
	TokenLimit int64  `json:"token_limit"`
	LimitMode  string `json:"limit_mode,omitempty"`
}

// Store provides transactional operations for one active coordinator. All job
// operations use a registered manifest ID and immutable job IDs.
type Store interface {
	Register(context.Context, Manifest) error
	Evidence(ctx context.Context, manifestID string) ([]Evidence, error)
	Balances(context.Context) ([]Balance, error)
	Claim(ctx context.Context, manifestID, jobID string, now time.Time) (Claim, error)
	Finish(ctx context.Context, jobID string, attempt int, out Outcome, now time.Time) error
	Resolve(context.Context, Resolution) error
	SaveGrades(context.Context, []Grade) error
	Grades(ctx context.Context, manifestID string) ([]Grade, error)
}
