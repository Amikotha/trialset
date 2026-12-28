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
