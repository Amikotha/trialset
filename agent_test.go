package trialset

import (
	"testing"
)

func TestSampleLimitsUseOnlyRequiredCounters(t *testing.T) {
	o := Outcome{TotalTokens: new(int64(3))}
	if got := sampleLimit(Case{TokenLimit: 6}, Profile{Protocol: Chat}, []Turn{{Outcome: o}}, o); got != "tokens" {
		t.Errorf("combined totals: %q", got)
	}
	if got := sampleLimit(Case{CostLimit: 1}, Profile{Protocol: Echo}, nil, Outcome{}); got != "" {
		t.Errorf("free echo: %q", got)
	}
	if got := sampleLimit(Case{CostLimit: 1}, Profile{Protocol: Chat}, nil, o); got != "unmetered" {
		t.Errorf("missing price split: %q", got)
	}
}
