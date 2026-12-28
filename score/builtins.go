package score

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"

	"github.com/shanthropic/trialset"
)

// Builtins returns a fresh registry of deterministic, offline scorers.
func Builtins() map[string]trialset.Scorer {
	return map[string]trialset.Scorer{
		"exact": Exact, "contains": Contains, "casefold": Casefold,
		"nonempty": Nonempty, "tool_sequence": ToolSequence,
	}
}

func accepted(ctx context.Context, e trialset.Evidence) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.State != trialset.Complete || e.Outcome == nil || e.Outcome.Kind != trialset.Accepted || e.Outcome.Limit != "" {
		return errors.New("scoring requires an accepted response")
	}
	return nil
}

func binary(match bool) trialset.Result {
	if match {
		return trialset.Result{Score: 1}
	}
	return trialset.Result{Score: 0}
}

// Contains matches a literal, case-sensitive substring. An empty reference always matches.
func Contains(ctx context.Context, e trialset.Evidence, reference string) (trialset.Result, error) {
	if err := accepted(ctx, e); err != nil {
		return trialset.Result{}, err
	}
	return binary(strings.Contains(e.Outcome.Answer(), reference)), nil
}

// Casefold compares the whole answer using Unicode simple case folding.
func Casefold(ctx context.Context, e trialset.Evidence, reference string) (trialset.Result, error) {
	if err := accepted(ctx, e); err != nil {
		return trialset.Result{}, err
	}
	return binary(strings.EqualFold(e.Outcome.Answer(), reference)), nil
}

// Nonempty requires at least one non-whitespace character and ignores the reference.
func Nonempty(ctx context.Context, e trialset.Evidence, _ string) (trialset.Result, error) {
	if err := accepted(ctx, e); err != nil {
		return trialset.Result{}, err
	}
	return binary(strings.TrimSpace(e.Outcome.Answer()) != ""), nil
}

// ToolSequence compares the ordered tool names in all continued turns and the
// final response against a JSON array of names. IDs and arguments are ignored.
func ToolSequence(ctx context.Context, e trialset.Evidence, reference string) (trialset.Result, error) {
	if err := accepted(ctx, e); err != nil {
		return trialset.Result{}, err
	}
	var want []string
	if err := json.Unmarshal([]byte(reference), &want); err != nil || want == nil {
		return trialset.Result{}, errors.New("tool_sequence requires a JSON array of names")
	}
	for _, name := range want {
		if name == "" || strings.TrimSpace(name) != name {
			return trialset.Result{}, errors.New("invalid tool_sequence name")
		}
	}
	var got []string
	for _, turn := range e.Turns {
		for _, call := range turn.Outcome.ToolCalls {
			got = append(got, call.Name)
		}
	}
	for _, call := range e.Outcome.ToolCalls {
		got = append(got, call.Name)
	}
	return binary(slices.Equal(got, want)), nil
}
