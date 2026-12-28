package trialset

import "math/big"

// Estimate summarizes one account's workload, in first-profile order. Decimal
// strings keep aggregate quantities exact even when they exceed 64 bits.
type Estimate struct {
	Account   string `json:"account"`
	Currency  string `json:"currency"`
	Cap       int64  `json:"cap"`
	Jobs      int    `json:"jobs"`
	Tokens    string `json:"tokens"`
	Cost      string `json:"cost"`
	WithinCap bool   `json:"within_cap"`
}

// Estimates assumes one full reservation for every allowed turn, ignoring
// early stops, prior work, held funds and retries. It does not contact providers
// or read a store. Call it on a manifest returned by Plan or LoadManifest. It
// returns nil if any job references a missing profile.
func (m Manifest) Estimates() []Estimate {
	type total struct {
		estimate     Estimate
		tokens, cost big.Int
	}
	totals := make(map[string]*total)
	var ordered []*total
	profiles := make(map[string]Profile, len(m.Config.Profiles))
	for _, p := range m.Config.Profiles {
		profiles[p.ID] = p
		if totals[p.Account] == nil {
			t := &total{estimate: Estimate{Account: p.Account, Currency: p.Currency, Cap: p.Cap}}
			totals[p.Account] = t
			ordered = append(ordered, t)
		}
	}
	for _, j := range m.Jobs {
		p, ok := profiles[j.ProfileID]
		if !ok {
			return nil
		}
		t := totals[p.Account]
		t.estimate.Jobs++
		turns := big.NewInt(int64(max(1, j.TurnLimit)))
		var amount big.Int
		t.tokens.Add(&t.tokens, amount.Mul(big.NewInt(p.InputBound+p.MaxOutput), turns))
		t.cost.Add(&t.cost, amount.Mul(big.NewInt(j.Reserve), turns))
	}
	result := make([]Estimate, len(ordered))
	for i, t := range ordered {
		t.estimate.Tokens = t.tokens.String()
		t.estimate.Cost = t.cost.String()
		t.estimate.WithinCap = t.cost.Cmp(big.NewInt(t.estimate.Cap)) <= 0
		result[i] = t.estimate
	}
	return result
}
