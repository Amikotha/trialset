package score

import (
	"context"
	"errors"

	"github.com/shanthropic/trialset"
)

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
