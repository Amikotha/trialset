package trialset

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Report counts jobs in one manifest. Balances cover the entire store. A
// completed answer with missing usage appears in Unsettled until reconciled.
type Report struct {
	Total     int       `json:"total"`
	Completed int       `json:"completed"`
	Pending   int       `json:"pending"`
	Running   int       `json:"running"`
	Blocked   int       `json:"blocked"`
	Stopped   []Gap     `json:"stopped,omitempty"`
	Missing   []Gap     `json:"missing"`
	Unsettled []Gap     `json:"unsettled"`
	Balances  []Balance `json:"balances"`
}

// Gap reports the current job state and latest attempt (zero if untouched).
// The reason can describe a previous outcome even after a retry is authorized.
type Gap struct {
	JobID   string `json:"job_id"`
	State   State  `json:"state"`
	Attempt int    `json:"attempt"`
	Reason  string `json:"reason"`
}

// ValidRevision reports whether s is a valid scoring rule revision.
func ValidRevision(s string) bool { return validLabel(s) }

// Status registers a frozen manifest if needed and reads progress offline.
func Status(ctx context.Context, s Store, m Manifest) (Report, error) {
	if err := Validate(m); err != nil {
		return Report{}, err
	}
	if err := s.Register(ctx, m); err != nil {
		return Report{}, err
	}
	rows, err := s.Evidence(ctx, m.ID)
	if err != nil {
		return Report{}, err
	}
	if len(rows) != len(m.Jobs) {
		return Report{}, errors.New("store returned incomplete job list")
	}
	balances, err := s.Balances(ctx)
	if err != nil {
		return Report{}, err
	}
	r := Report{Total: len(rows), Balances: balances}
	for i, e := range rows {
		if e.Job != m.Jobs[i] {
			return Report{}, fmt.Errorf("store returned unexpected job at index %d", i)
		}
		gap := Gap{JobID: e.Job.ID, State: e.State, Attempt: e.Attempt, Reason: string(e.State)}
		if e.Outcome != nil {
			gap.Reason = string(e.Outcome.Kind)
			if e.Outcome.Code != "" {
				gap.Reason += ": " + e.Outcome.Code
			}
		}
		switch e.State {
		case Complete:
			r.Completed++
			if e.Outcome != nil && e.Outcome.Limit != "" {
				gap.Reason = e.Outcome.Limit
				r.Stopped = append(r.Stopped, gap)
			}
			gap.Reason = "unsettled usage"
		case Pending:
			r.Pending++
		case Running:
			r.Running++
		case Blocked:
			r.Blocked++
		default:
			return Report{}, fmt.Errorf("invalid job state at index %d", i)
		}
		if e.State != Complete {
			r.Missing = append(r.Missing, gap)
		}
		if e.Attempt > 0 && e.Cost == nil && (e.State == Blocked || e.State == Complete) {
			r.Unsettled = append(r.Unsettled, gap)
		}
	}
	return r, nil
}

// Resolve records an operator's reconciliation. It never sends a request.
func Resolve(ctx context.Context, s Store, m Manifest, r Resolution) error {
	if err := Validate(m); err != nil {
		return err
	}
	if r.Attempt < 1 || r.Attempt > MaxTurns*MaxAttempts || r.Cost == nil || *r.Cost < 0 || r.Tokens != nil && *r.Tokens < 0 || strings.TrimSpace(r.Reason) == "" || strings.TrimSpace(r.Evidence) == "" {
		return errors.New("resolution requires an attempt, nonnegative cost, reason and provider evidence")
	}
	if r.Retry && !r.NoGeneration {
		return errors.New("retry requires confirmation of no generation and an available attempt")
	}
	for _, j := range m.Jobs {
		if j.ID == r.JobID {
			if limit := max(1, j.TurnLimit) * MaxAttempts; r.Attempt > limit || r.Retry && r.Attempt == limit {
				return errors.New("attempt exceeds job limit")
			}
			if err := s.Register(ctx, m); err != nil {
				return err
			}
			return s.Resolve(ctx, r)
		}
	}
	return errors.New("resolution job is outside this manifest")
}
