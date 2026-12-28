package trialset

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"hash"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxJobs = 100_000

var (
	profileIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	toolNamePattern  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	currencyPattern  = regexp.MustCompile(`^[A-Z]{3}$`)
	endpointPattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Plan freezes a copy of the inputs and expands at most 100,000 jobs in
// case, profile, then repeat order. Repeats start at one; the Go zero value
// requests one repeat. InputBound is the caller's bound including framing.
func Plan(cfg Config, cases []Case) (Manifest, error) {
	if cfg.Repeats == 0 {
		cfg.Repeats = 1
	}
	reserves, err := checkConfig(cfg)
	if err != nil {
		return Manifest{}, err
	}
	if len(cases) == 0 || len(cases) > maxJobs/len(cfg.Profiles)/cfg.Repeats {
		return Manifest{}, fmt.Errorf("plan must contain 1 to %d jobs", maxJobs)
	}
	if err := checkCases(cases); err != nil {
		return Manifest{}, err
	}
	cfg.Profiles = slices.Clone(cfg.Profiles)
	for i, p := range cfg.Profiles {
		cfg.Profiles[i].Temperature = clonePtr(p.Temperature)
	}
	m := Manifest{
		Config: cfg, Cases: slices.Clone(cases),
		Jobs: make([]Job, 0, len(cases)*len(cfg.Profiles)*cfg.Repeats),
	}
	for i, c := range m.Cases {
		m.Cases[i].Messages = copyMessages(c.Messages)
		m.Cases[i].FollowUps = slices.Clone(c.FollowUps)
		m.Cases[i].Tools = slices.Clone(c.Tools)
		// Hash the shared prompt and generation policy once across profiles.
		prompt, err := caseDigest(c)
		if err != nil {
			return Manifest{}, err
		}
		turns := c.MaxTurns
		if turns == 0 && len(c.FollowUps) != 0 {
			turns = 1 + len(c.FollowUps)
		}
		for k, p := range cfg.Profiles {
			digest, err := planDigest(struct {
				Schema, Protocol, MessagesDigest string
				Settings                         Request
			}{Schema, p.Protocol, prompt, renderRequest(p, nil)})
			if err != nil {
				return Manifest{}, err
			}
			for repeat := 1; repeat <= cfg.Repeats; repeat++ {
				// Only the identity of the work belongs here. Batch revision,
				// matrix position, prices and operational limits can change.
				id, err := planDigest(struct {
					Schema, Experiment, Case, Group, Variant string
					Profile, Revision, Endpoint, Expected    string
					Repeat                                   int
					RequestDigest                            string
				}{Schema, cfg.Experiment, c.ID, c.Group, c.Variant,
					p.ID, p.Revision, p.EndpointHash, p.ExpectedModel(), repeat, digest})
				if err != nil {
					return Manifest{}, err
				}
				m.Jobs = append(m.Jobs, Job{
					ID: id, CaseID: c.ID, ProfileID: p.ID, Repeat: repeat,
					Digest: digest, Reserve: reserves[k], TurnLimit: turns,
				})
			}
		}
	}
	// Commit to the complete ordered manifest with its own ID still empty.
	h := &manifestHash{Hash: sha256.New()}
	if err := json.MarshalWrite(h, m); err != nil {
		return Manifest{}, err
	}
	m.ID = hex.EncodeToString(h.Sum(nil))
	return m, nil
}

// Stream the manifest and leave room for the final ID and a trailing newline.
type manifestHash struct {
	hash.Hash
	size int
}

func (h *manifestHash) Write(b []byte) (int, error) {
	if len(b) > maxManifestBytes-65-h.size {
		return 0, errors.New("manifest too large")
	}
	h.size += len(b)
	return h.Hash.Write(b)
}

// Validate reconstructs all identities, reservations and job positions from
// the frozen configuration and cases. A manifest must already have defaults set.
func Validate(m Manifest) error {
	if m.Config.Repeats < 1 || len(m.Jobs) == 0 || len(m.Jobs) > maxJobs {
		return errors.New("invalid manifest repeats or job count")
	}
	want, err := Plan(m.Config, m.Cases)
	if err != nil {
		return err
	}
	if m.ID != want.ID || !slices.Equal(m.Jobs, want.Jobs) {
		return errors.New("manifest ID or jobs differ from the recomputed plan")
	}
	return nil
}

// The v1 encoding uses typed structs in declaration order, with no maps or
// intermediate conversions of integer fields to floating point.
func planDigest(v any) (string, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func caseDigest(c Case) (string, error) {
	// Preserve the v1 message-only encoding for cases with no additional policy.
	if len(c.FollowUps) == 0 && len(c.Tools) == 0 && c.MaxTurns == 0 &&
		c.TokenLimit == 0 && c.CostLimit == 0 && c.Agent == "" && c.AgentRevision == "" {
		return planDigest(c.Messages)
	}
	// Case labels are bound separately in the job ID.
	return planDigest(struct {
		Messages      []Message  `json:"messages"`
		FollowUps     []string   `json:"follow_ups,omitempty"`
		Tools         []ToolSpec `json:"tools,omitempty"`
		MaxTurns      int        `json:"max_turns,omitzero"`
		TokenLimit    int64      `json:"token_limit,omitzero"`
		CostLimit     int64      `json:"cost_limit,omitzero"`
		Agent         string     `json:"agent,omitempty"`
		AgentRevision string     `json:"agent_revision,omitempty"`
	}{c.Messages, c.FollowUps, c.Tools, c.MaxTurns, c.TokenLimit, c.CostLimit, c.Agent, c.AgentRevision})
}

func validLabel(s string) bool {
	return s != "" && len(s) <= 256 && utf8.ValidString(s) && strings.TrimSpace(s) == s &&
		!strings.Contains(s, "://") && strings.IndexFunc(s, unicode.IsControl) < 0
}

func checkCases(cases []Case) error {
	seen := make(map[string]bool, len(cases))
	remaining := maxJSONLBytes
	for i, c := range cases {
		if !validLabel(c.ID) || (c.Group != "" && !validLabel(c.Group)) || (c.Variant != "" && !validLabel(c.Variant)) {
			return fmt.Errorf("case %d: invalid case_id, group_id or variant", i+1)
		}
		if seen[c.ID] {
			return fmt.Errorf("case %d: duplicate case_id", i+1)
		}
		seen[c.ID] = true
		if err := checkPrompt(c, &remaining); err != nil {
			return fmt.Errorf("case %d: %w", i+1, err)
		}
	}
	return nil
}

func checkPrompt(c Case, remaining *int) error {
	if c.TokenLimit < 0 || c.CostLimit < 0 {
		return errors.New("token_limit and cost_limit must be nonnegative")
	}
	if c.Agent != "" || c.AgentRevision != "" {
		if !validLabel(c.Agent) || !validLabel(c.AgentRevision) || len(c.FollowUps) != 0 {
			return errors.New("custom agents require agent and agent_revision and cannot use follow_ups")
		}
	}
	if declares(c, "submit") && (len(c.FollowUps) != 0 || c.Agent != "") {
		return errors.New("submit cannot be combined with follow_ups or a custom agent")
	}
	if (len(c.Tools) != 0 || c.Agent != "") && c.MaxTurns < 2 {
		return errors.New("tools and custom agents require explicit max_turns of at least 2")
	}
	if len(c.FollowUps) >= MaxTurns || c.MaxTurns > MaxTurns || (c.MaxTurns != 0 && c.MaxTurns <= len(c.FollowUps)) {
		return fmt.Errorf("max_turns must cover the initial prompt and follow_ups within %d turns", MaxTurns)
	}
	if len(c.Messages) == 0 || len(c.Messages) > 128 || c.Messages[len(c.Messages)-1].Role != "user" {
		return errors.New("expected 1 to 128 messages ending with a user message")
	}
	left := min(maxLineBytes, *remaining)
	validText := func(s string) bool {
		if len(s) == 0 || len(s) > left || !utf8.ValidString(s) {
			return false
		}
		left -= len(s)
		*remaining -= len(s)
		return true
	}
	want := "user"
	for i, msg := range c.Messages {
		if msg.ToolCalls != nil || msg.ToolCallID != "" || !validText(msg.Content) {
			return fmt.Errorf("message %d: expected nonempty UTF-8 text within size limits and no tool fields", i+1)
		}
		if i == 0 && msg.Role == "system" {
			continue
		}
		if msg.Role != want {
			return fmt.Errorf("message %d: expected %s role", i+1, want)
		}
		if want == "user" {
			want = "assistant"
		} else {
			want = "user"
		}
	}
	for i, prompt := range c.FollowUps {
		if !validText(prompt) {
			return fmt.Errorf("follow-up %d: empty, invalid UTF-8 or oversized content", i+1)
		}
	}
	if len(c.Tools) > 32 {
		return errors.New("expected at most 32 tools")
	}
	names := make(map[string]bool, len(c.Tools))
	for i, tool := range c.Tools {
		if !toolNamePattern.MatchString(tool.Name) || names[tool.Name] || !validLabel(tool.Revision) {
			return fmt.Errorf("tool %d: invalid or duplicate name or invalid revision", i+1)
		}
		names[tool.Name] = true
		if !validText(tool.Description) || strings.TrimSpace(tool.Description) == "" {
			return fmt.Errorf("tool %d: invalid description", i+1)
		}
		var schema struct {
			Type string `json:"type"`
		}
		if !validText(tool.Parameters) || json.Unmarshal([]byte(tool.Parameters), &schema) != nil || schema.Type != "object" {
			return fmt.Errorf("tool %d: parameters must be a JSON schema with type object", i+1)
		}
	}
	return nil
}

func checkConfig(cfg Config) ([]int64, error) {
	if cfg.Schema != Schema || !validLabel(cfg.Experiment) || !validLabel(cfg.Revision) {
		return nil, fmt.Errorf("expected schema %s, experiment and revision", Schema)
	}
	if cfg.Repeats < 1 || len(cfg.Profiles) == 0 || len(cfg.Profiles) > maxJobs/cfg.Repeats {
		return nil, errors.New("invalid profile count or repeats")
	}
	seen := make(map[string]bool)
	pools, accounts := make(map[string]Profile), make(map[string]Profile)
	reserves := make([]int64, len(cfg.Profiles))
	for i, p := range cfg.Profiles {
		reserve, err := profileReserve(p)
		if err != nil {
			return nil, fmt.Errorf("profile %d: %w", i+1, err)
		}
		if seen[p.ID] {
			return nil, fmt.Errorf("profile %d: duplicate id", i+1)
		}
		if q, ok := pools[p.Pool]; ok && (q.RPM != p.RPM || q.TPM != p.TPM || q.Concurrency != p.Concurrency) {
			return nil, fmt.Errorf("profile %d: conflicting pool limits", i+1)
		}
		if p.LimitMode == "" {
			p.LimitMode = "reserve"
		}
		if q, ok := accounts[p.Account]; ok && (q.Cap != p.Cap || q.Currency != p.Currency ||
			q.LimitMode != p.LimitMode || q.TokenLimit != p.TokenLimit) {
			return nil, fmt.Errorf("profile %d: conflicting account limits or currency", i+1)
		}
		seen[p.ID], pools[p.Pool], accounts[p.Account] = true, p, p
		reserves[i] = reserve
	}
	return reserves, nil
}

func profileReserve(p Profile) (int64, error) {
	if !validLabel(p.ID) || !profileIDPattern.MatchString(p.ID) || !validLabel(p.Revision) || !validLabel(p.Model) ||
		!validLabel(p.ExpectedModel()) || !validLabel(p.Pool) || !validLabel(p.Account) || !currencyPattern.MatchString(p.Currency) {
		return 0, errors.New("invalid id, revision, model, pool, account or currency")
	}
	if p.MaxOutput < 1 || p.InputBound < 1 || p.Concurrency < 1 || p.RPM < 1 || p.TPM < 1 {
		return 0, errors.New("max_output, input_bound, concurrency, rpm and tpm must be positive")
	}
	if p.InputBound > p.TPM-p.MaxOutput {
		return 0, errors.New("input_bound plus max_output exceeds tpm")
	}
	if p.TokenLimit < 0 || (p.LimitMode != "" && p.LimitMode != "reserve" && p.LimitMode != "usage") {
		return 0, errors.New("expected nonnegative token_limit and limit_mode reserve or usage")
	}
	switch p.Protocol {
	case Echo:
		if p.Cap != 0 || p.InputPrice != 0 || p.OutputPrice != 0 || p.Fee != 0 || p.EndpointHash != "" || p.Temperature != nil || p.ExpectedModel() != p.Model {
			return 0, errors.New("echo requires zero costs and cap, the requested model, and no endpoint or temperature")
		}
	case Chat:
		if !endpointPattern.MatchString(p.EndpointHash) || p.Cap < 1 || p.InputPrice < 1 || p.OutputPrice < 1 {
			return 0, errors.New("chat requires a lowercase SHA-256 endpoint_hash, positive cap and positive token prices")
		}
		if t := p.Temperature; t != nil && (math.IsNaN(*t) || *t < 0 || *t > 2) {
			return 0, errors.New("temperature must be in [0, 2]")
		}
	default:
		return 0, errors.New("unsupported protocol")
	}
	return p.Cost(p.InputBound, p.MaxOutput)
}
