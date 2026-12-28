// Package score provides offline scorers for saved Trialset responses.
package score

import (
	"context"

	"github.com/shanthropic/trialset"
)

// Exact scores 1 for byte-for-byte equality of the entire visible answer and
// reference, and 0 otherwise. Register it under the scorer ID "exact".
func Exact(ctx context.Context, e trialset.Evidence, reference string) (trialset.Result, error) {
	if err := accepted(ctx, e); err != nil {
		return trialset.Result{}, err
	}
	return binary(e.Outcome.Answer() == reference), nil
}
