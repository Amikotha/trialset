package trialset

import (
	"math"
	"strings"
	"testing"
)

func plannerInputs() (Config, []Case) {
	p := Profile{
		ID: "p", Revision: "v1", Protocol: Chat, EndpointHash: strings.Repeat("a", 64),
		Model: "org/model:1", MaxOutput: 10, Temperature: new(float64),
		Account: "a", Currency: "USD", Cap: 1000, InputBound: 20,
		InputPrice: 2, OutputPrice: 3, Fee: 1,
		Pool: "q", Concurrency: 1, RPM: 10, TPM: 100,
	}
	cfg := Config{Schema: Schema, Experiment: "example", Revision: "b1", Profiles: []Profile{p}}
	c := Case{ID: "01", Group: "g", Variant: "a", Messages: []Message{{Role: "system", Content: "copy"}, {Role: "user", Content: "é "}}}
	return cfg, []Case{c}
}

func mustPlannerManifest(t *testing.T, cfg Config, cases []Case) Manifest {
	t.Helper()
	m, err := Plan(cfg, cases)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestPlanOrderAndCopies(t *testing.T) {
	cfg, cases := plannerInputs()
	cfg.Repeats = 2
	p := cfg.Profiles[0]
	p.ID = "p2"
	cfg.Profiles = append(cfg.Profiles, p)
	cases = append(cases, Case{ID: "02", Messages: []Message{{Role: "user", Content: "hi"}}})
	m := mustPlannerManifest(t, cfg, cases)
	if len(m.Jobs) != 8 {
		t.Fatalf("expected 8 jobs, got %d", len(m.Jobs))
	}
	seen := make(map[string]bool)
	for i, j := range m.Jobs {
		if seen[j.ID] || j.CaseID != cases[i/4].ID ||
			j.ProfileID != cfg.Profiles[i/2%2].ID || j.Repeat != 1+i%2 || j.Reserve != 71 ||
			j.Digest != m.Jobs[i/4*4].Digest {
			t.Fatalf("unexpected job %d: %+v", i, j)
		}
		seen[j.ID] = true
	}
	*cfg.Profiles[0].Temperature = 1
	cfg.Profiles[0].Model = "changed"
	cases[0].Messages[0].Content = "changed"
	cases[1].ID = "changed"
	if err := Validate(m); err != nil {
		t.Fatalf("manifest retained mutable input: %v", err)
	}
	m.Jobs[0], m.Jobs[1] = m.Jobs[1], m.Jobs[0]
	if err := Validate(m); err == nil {
		t.Fatal("accepted reordered jobs")
	}
}

func TestPlanIdentity(t *testing.T) {
	cfg, cases := plannerInputs()
	m := mustPlannerManifest(t, cfg, cases)
	base := m.Jobs[0]
	// Pin the v1 encoding for previously frozen plans.
	if base.Digest != "fe72f9c337aa579235e24534b402e1e3ca7499b8c058d1395d885ab33944c612" ||
		base.ID != "90abcc51c766c77a16311332ba8205600d34e02c23834aa2ea2dc608f63cc82b" ||
		m.ID != "ecd88cd839ea2741bc540fa4100dafd620e470094f2b540946645316f454ba91" {
		t.Fatalf("changed v1 identities: request %s, job %s, manifest %s", base.Digest, base.ID, m.ID)
	}
	for _, tc := range []struct {
		name         string
		change       func(*Config, *Profile, *Case)
		job, request bool
	}{
		{"batch", func(c *Config, _ *Profile, _ *Case) { c.Revision, c.Repeats = "b2", 2 }, false, false},
		{"cost", func(_ *Config, p *Profile, _ *Case) { p.Fee++; p.Cap++; p.InputPrice++; p.OutputPrice++ }, false, false},
		{"quota", func(_ *Config, p *Profile, _ *Case) { p.RPM++; p.TPM++; p.Concurrency++; p.InputBound++ }, false, false},
		{"account limits", func(_ *Config, p *Profile, _ *Case) { p.LimitMode, p.TokenLimit = "usage", 150 }, false, false},
		{"experiment", func(c *Config, _ *Profile, _ *Case) { c.Experiment = "fresh" }, true, false},
		{"revision", func(_ *Config, p *Profile, _ *Case) { p.Revision = "v2" }, true, false},
		{"endpoint", func(_ *Config, p *Profile, _ *Case) { p.EndpointHash = strings.Repeat("b", 64) }, true, false},
		{"served", func(_ *Config, p *Profile, _ *Case) { p.ServedModel = "snapshot" }, true, false},
		{"case", func(_ *Config, _ *Profile, c *Case) { c.ID = "1" }, true, false},
		{"group", func(_ *Config, _ *Profile, c *Case) { c.Group = "g2" }, true, false},
		{"variant", func(_ *Config, _ *Profile, c *Case) { c.Variant = "b" }, true, false},
		{"temperature presence", func(_ *Config, p *Profile, _ *Case) { p.Temperature = nil }, true, true},
		{"model", func(_ *Config, p *Profile, _ *Case) { p.Model += "2" }, true, true},
		{"output", func(_ *Config, p *Profile, _ *Case) { p.MaxOutput++ }, true, true},
		{"whitespace", func(_ *Config, _ *Profile, c *Case) { c.Messages[1].Content = "é" }, true, true},
		{"unicode", func(_ *Config, _ *Profile, c *Case) { c.Messages[1].Content = "e\u0301 " }, true, true},
		{"system", func(_ *Config, _ *Profile, c *Case) { c.Messages = c.Messages[1:] }, true, true},
		{"follow-ups", func(_ *Config, _ *Profile, c *Case) { c.FollowUps = []string{"again"} }, true, true},
		{"turns", func(_ *Config, _ *Profile, c *Case) { c.MaxTurns = 3 }, true, true},
		{"sample tokens", func(_ *Config, _ *Profile, c *Case) { c.TokenLimit = 10 }, true, true},
		{"sample cost", func(_ *Config, _ *Profile, c *Case) { c.CostLimit = 10 }, true, true},
	} {
		cfg, cases := plannerInputs()
		tc.change(&cfg, &cfg.Profiles[0], &cases[0])
		next := mustPlannerManifest(t, cfg, cases)
		j := next.Jobs[0]
		if next.ID == m.ID || (j.ID != base.ID) != tc.job || (j.Digest != base.Digest) != tc.request {
			t.Errorf("unexpected identities after %s change: %+v", tc.name, j)
		}
	}
}

func TestPlanRejectsInvalidSettings(t *testing.T) {
	for name, change := range map[string]func(*Profile){
		"id": func(p *Profile) { p.ID = "bad/id" }, "protocol": func(p *Profile) { p.Protocol = "other" },
		"URL": func(p *Profile) { p.Model = "https://invalid" }, "hash": func(p *Profile) { p.EndpointHash = strings.Repeat("A", 64) },
		"currency": func(p *Profile) { p.Currency = "Usd" }, "cap": func(p *Profile) { p.Cap = 0 },
		"input": func(p *Profile) { p.InputBound = 0 }, "output": func(p *Profile) { p.MaxOutput = 0 },
		"rpm": func(p *Profile) { p.RPM = 0 }, "tpm": func(p *Profile) { p.TPM = 0 },
		"concurrency": func(p *Profile) { p.Concurrency = 0 }, "fee": func(p *Profile) { p.Fee = -1 },
		"mode": func(p *Profile) { p.LimitMode = "other" }, "tokens": func(p *Profile) { p.TokenLimit = -1 },
		"input price": func(p *Profile) { p.InputPrice = 0 }, "output price": func(p *Profile) { p.OutputPrice = 0 },
		"nan": func(p *Profile) { *p.Temperature = math.NaN() }, "high": func(p *Profile) { *p.Temperature = 2.1 },
		"token overflow":   func(p *Profile) { p.TPM, p.InputBound, p.InputPrice = math.MaxInt64, math.MaxInt64, 1 },
		"product overflow": func(p *Profile) { p.InputPrice = math.MaxInt64 },
		"sum overflow":     func(p *Profile) { p.Fee = math.MaxInt64 - 69 },
	} {
		cfg, cases := plannerInputs()
		change(&cfg.Profiles[0])
		if _, err := Plan(cfg, cases); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
	cfg, cases := plannerInputs()
	cfg.Repeats = maxJobs/2 + 1
	if _, err := Plan(cfg, append(cases, Case{ID: "2", Messages: cases[0].Messages})); err == nil {
		t.Fatal("accepted oversized matrix")
	}
}

func TestPlanSharedPolicies(t *testing.T) {
	cfg, cases := plannerInputs()
	for _, change := range []func(*Profile){
		func(p *Profile) { p.ID = "p" }, func(p *Profile) { p.Cap++ }, func(p *Profile) { p.Currency = "EUR" },
		func(p *Profile) { p.RPM++ }, func(p *Profile) { p.TPM++ }, func(p *Profile) { p.Concurrency++ },
		func(p *Profile) { p.LimitMode = "usage" }, func(p *Profile) { p.TokenLimit++ },
	} {
		other := cfg.Profiles[0]
		other.ID = "q"
		change(&other)
		cfg.Profiles = append(cfg.Profiles[:1], other)
		if _, err := Plan(cfg, cases); err == nil {
			t.Errorf("accepted conflicting profile: %+v", other)
		}
	}
}

func TestPlanRejectsInvalidMessages(t *testing.T) {
	cfg, _ := plannerInputs()
	for _, msgs := range [][]Message{
		nil, {{Role: "assistant", Content: "hi"}}, {{Role: "user"}}, {{Role: "user", Content: "\xff"}},
		{{Role: "user", Content: "hi"}, {Role: "user", Content: "hi"}},
		{{Role: "system", Content: "a"}, {Role: "system", Content: "b"}, {Role: "user", Content: "hi"}},
		{{Role: "user", Content: "hi", ToolCalls: []ToolCall{{ID: "x"}}}},
		{{Role: "user", Content: "hi", ToolCallID: "x"}},
	} {
		if _, err := Plan(cfg, []Case{{ID: "x", Messages: msgs}}); err == nil {
			t.Errorf("accepted messages: %+v", msgs)
		}
	}
}

func TestPlanConversation(t *testing.T) {
	cfg, cases := plannerInputs()
	cfg.Repeats = 2
	c := &cases[0]
	c.Messages = append(c.Messages, Message{Role: "assistant", Content: "é"}, Message{Role: "user", Content: "why?"})
	c.FollowUps = []string{"again", "summarize"}
	if j := mustPlannerManifest(t, cfg, cases).Jobs[0]; j.TurnLimit != 3 {
		t.Fatalf("default turn limit: %d", j.TurnLimit)
	}
	c.MaxTurns = 5
	c.Tools = []ToolSpec{{Name: "lookup", Revision: "v1", Description: "Find a word", Parameters: `{"type":"object","properties":{}}`}}
	m := mustPlannerManifest(t, cfg, cases)
	j := m.Jobs[0]
	c.Tools[0].Revision = "v2"
	c.FollowUps[0] = "changed"
	requests := m.Requests()
	for _, r := range []Request{m.Request(j), requests[j.ID]} {
		if j.TurnLimit != 5 || len(r.Messages) != 4 || len(r.Tools) != 1 || r.Tools[0].Revision != "v1" {
			t.Fatalf("unexpected initial request: %+v", r)
		}
		r.Messages[0].Content, r.Tools[0].Name = "changed", "changed"
	}
	other := requests[m.Jobs[1].ID]
	if other.Messages[0].Content != "copy" || other.Tools[0].Name != "lookup" || m.Validate() != nil {
		t.Fatal("mutable case data shared across manifest, inputs or requests")
	}
	c.FollowUps = nil
	c.Agent, c.AgentRevision = "tutor", "v1"
	prev := mustPlannerManifest(t, cfg, cases).Jobs[0]
	for _, field := range []*string{&c.Agent, &c.AgentRevision, &c.Tools[0].Revision} {
		*field += "2"
		next := mustPlannerManifest(t, cfg, cases).Jobs[0]
		if next.ID == prev.ID || next.Digest == prev.Digest {
			t.Fatalf("unchanged agent or tool identity after changing %q", *field)
		}
		prev = next
	}
}

func TestPlanRejectsInvalidConversation(t *testing.T) {
	tool := ToolSpec{Name: "lookup", Revision: "v1", Description: "Find a word", Parameters: `{"type":"object"}`}
	for name, change := range map[string]func(*Case){
		"implicit tool turns":  func(c *Case) { c.MaxTurns = 0 },
		"too many turns":       func(c *Case) { c.MaxTurns = MaxTurns + 1 },
		"too few turns":        func(c *Case) { c.FollowUps = []string{"a", "b"} },
		"empty prompt":         func(c *Case) { c.FollowUps = []string{""} },
		"cost":                 func(c *Case) { c.CostLimit = -1 },
		"tokens":               func(c *Case) { c.TokenLimit = -1 },
		"duplicate":            func(c *Case) { c.Tools = append(c.Tools, tool) },
		"name":                 func(c *Case) { c.Tools[0].Name = "bad.name" },
		"revision":             func(c *Case) { c.Tools[0].Revision = "" },
		"description":          func(c *Case) { c.Tools[0].Description = "" },
		"schema":               func(c *Case) { c.Tools[0].Parameters = `{"type":"array"}` },
		"agent only":           func(c *Case) { c.Agent = "a" },
		"revision only":        func(c *Case) { c.AgentRevision = "v1" },
		"agent script":         func(c *Case) { c.Agent, c.AgentRevision, c.FollowUps = "a", "v1", []string{"b"} },
		"implicit agent turns": func(c *Case) { c.Agent, c.AgentRevision, c.Tools, c.MaxTurns = "a", "v1", nil, 0 },
	} {
		cfg, cases := plannerInputs()
		cases[0].MaxTurns, cases[0].Tools = 2, []ToolSpec{tool}
		change(&cases[0])
		if _, err := Plan(cfg, cases); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
}
