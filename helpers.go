package trialset

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"math"
)

// Cost computes the charge in billionths of the account currency. Callers
// must round each token price up to an integer when preparing the profile.
func (p Profile) Cost(input, output int64) (int64, error) {
	if input < 0 || output < 0 || p.InputPrice < 0 || p.OutputPrice < 0 || p.Fee < 0 {
		return 0, errors.New("negative usage or price")
	}
	total := p.Fee
	for _, pair := range [2][2]int64{{input, p.InputPrice}, {output, p.OutputPrice}} {
		n, price := pair[0], pair[1]
		if price != 0 && n > (math.MaxInt64-total)/price {
			return 0, errors.New("cost exceeds int64 range")
		}
		total += n * price
	}
	return total, nil
}

// ExpectedModel is the single permitted served model ID.
func (p Profile) ExpectedModel() string {
	if p.ServedModel != "" {
		return p.ServedModel
	}
	return p.Model
}

// ResponseID binds accepted evidence to the generating attempt. Elapsed time
// and later accounting corrections never affect this identity.
func ResponseID(jobID string, attempt int, out Outcome) (string, error) {
	if jobID == "" || attempt < 1 || attempt > MaxTurns*MaxAttempts || out.Kind != Accepted {
		return "", errors.New("response requires a job and accepted attempt")
	}
	data, err := json.Marshal(struct {
		Schema  string
		Job     string
		Attempt int
		Answer  Outcome
	}{Schema, jobID, attempt, out})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// Profile looks up an ID and returns a detached copy, or the zero value.
func (m Manifest) Profile(id string) Profile {
	for _, p := range m.Config.Profiles {
		if p.ID == id {
			p.Temperature = clonePtr(p.Temperature)
			return p
		}
	}
	return Profile{}
}

func renderRequest(p Profile, messages []Message) Request {
	return Request{
		Model: p.Model, Messages: copyMessages(messages), MaxOutput: p.MaxOutput,
		Temperature: clonePtr(p.Temperature),
	}
}

// Request renders the initial request for one job. The provider can safely mutate
// the returned copy. Missing case or profile references yield a zero Request.
func (m Manifest) Request(job Job) Request {
	p := m.Profile(job.ProfileID)
	if p.ID != "" {
		for _, c := range m.Cases {
			if c.ID == job.CaseID {
				return turnRequest(p, c, nil)
			}
		}
	}
	return Request{}
}

// Requests renders initial requests in linear time. Each job gets its own copy.
func (m Manifest) Requests() map[string]Request {
	profiles := make(map[string]Profile, len(m.Config.Profiles))
	for _, p := range m.Config.Profiles {
		profiles[p.ID] = p
	}
	cases := make(map[string]Case, len(m.Cases))
	for _, c := range m.Cases {
		cases[c.ID] = c
	}
	requests := make(map[string]Request, len(m.Jobs))
	for _, j := range m.Jobs {
		requests[j.ID] = turnRequest(profiles[j.ProfileID], cases[j.CaseID], nil)
	}
	return requests
}

// Validate verifies the plan before use.
func (m Manifest) Validate() error { return Validate(m) }
