package trialset

import (
	"math"
	"slices"
	"testing"
)

func TestAccountEstimates(t *testing.T) {
	cfg, cases := plannerInputs()
	a := cfg.Profiles[0]
	a.Account, a.Cap, a.TPM = "z", math.MaxInt64, math.MaxInt64
	a.InputBound, a.MaxOutput = math.MaxInt64-1, 1
	a.InputPrice, a.OutputPrice, a.Fee = 1, 1, 0
	b, c := a, a
	b.ID = "b"
	c.ID, c.Account, c.Currency = "c", "a", "EUR"
	c.InputBound, c.Fee, c.Cap = 1, 3, 5
	cfg.Profiles = []Profile{a, c, b}
	m := mustPlannerManifest(t, cfg, cases)
	want := []Estimate{
		{Account: "z", Currency: "USD", Cap: math.MaxInt64, Jobs: 2, Tokens: "18446744073709551614", Cost: "18446744073709551614", WithinCap: false},
		{Account: "a", Currency: "EUR", Cap: 5, Jobs: 1, Tokens: "2", Cost: "5", WithinCap: true},
	}
	if got := m.Estimates(); !slices.Equal(got, want) {
		t.Fatalf("estimates: %+v", got)
	}
	cases[0].FollowUps = []string{"again"}
	m = mustPlannerManifest(t, cfg, cases)
	want[0].Tokens, want[0].Cost = "36893488147419103228", "36893488147419103228"
	want[1].Tokens, want[1].Cost, want[1].WithinCap = "4", "10", false
	if got := m.Estimates(); !slices.Equal(got, want) {
		t.Fatalf("two-turn estimates: %+v", got)
	}
}
