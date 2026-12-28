package echo

import (
	"context"
	"reflect"
	"testing"

	"github.com/shanthropic/trialset"
)

func TestGenerateCanceledBeforeWork(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got := (Provider{}).Generate(ctx, trialset.Request{})
	if !reflect.DeepEqual(got, trialset.Outcome{Kind: trialset.NotSent, Code: "canceled"}) {
		t.Fatalf("canceled outcome: %+v", got)
	}
}

func TestToolLoop(t *testing.T) {
	const prompt = `{"call":"lookup","arguments":{"x": 1}}`
	p := Provider{}
	r := trialset.Request{Messages: []trialset.Message{{Role: "user", Content: prompt}}}
	if got := p.Generate(t.Context(), r); got.Text != prompt || got.Finish != "stop" {
		t.Fatalf("without tools: %+v", got)
	}
	r.Tools = []trialset.ToolSpec{{Name: "lookup", Parameters: `{}`}}
	got := p.Generate(t.Context(), r)
	calls := []trialset.ToolCall{{ID: "echo_1", Name: "lookup", Arguments: `{"x": 1}`}}
	if got.Kind != trialset.Accepted || got.Finish != "tool_calls" || got.Text != "" || !reflect.DeepEqual(got.ToolCalls, calls) {
		t.Fatalf("tool request: %+v", got)
	}
	r.Messages = append(r.Messages, trialset.Message{Role: "assistant", ToolCalls: calls}, trialset.Message{Role: "tool", ToolCallID: calls[0].ID, Content: prompt})
	if got := p.Generate(t.Context(), r); got.Text != prompt || got.Finish != "stop" {
		t.Fatalf("tool result: %+v", got)
	}
	for _, text := range []string{`{"call":"other","arguments":{}}`, `{"call":"lookup","arguments":null}`, `{"call":"lookup","arguments":{}} extra`} {
		r.Messages = []trialset.Message{{Role: "user", Content: text}}
		if got := p.Generate(t.Context(), r); got.Text != text || got.Finish != "stop" {
			t.Fatalf("expected verbatim echo: %+v", got)
		}
	}
}

func TestRejectsChatProfile(t *testing.T) {
	if err := (Provider{}).CheckProfile(trialset.Profile{Protocol: trialset.Chat}); err == nil {
		t.Fatal("accepted chat profile")
	}
}
