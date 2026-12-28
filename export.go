package trialset

import (
	"cmp"
	"fmt"
	"slices"
)

func exportGrades(grades []Grade, revision string, order map[string]int) ([]*Grade, error) {
	var selected []*Grade
	for i := range grades {
		g := &grades[i]
		if revision != "" && g.Revision != revision {
			continue
		}
		if _, ok := order[g.ResponseID]; !ok {
			return nil, fmt.Errorf("grade %d has no matching response", i)
		}
		if err := g.Validate(); err != nil {
			return nil, fmt.Errorf("invalid grade at index %d: %w", i, err)
		}
		selected = append(selected, g)
	}
	compare := func(a, b *Grade) int {
		return cmp.Or(cmp.Compare(order[a.ResponseID], order[b.ResponseID]),
			cmp.Compare(a.Scorer, b.Scorer), cmp.Compare(a.KeyRevision, b.KeyRevision), cmp.Compare(a.Revision, b.Revision))
	}
	slices.SortFunc(selected, compare)
	for i := 1; i < len(selected); i++ {
		if compare(selected[i-1], selected[i]) == 0 {
			return nil, fmt.Errorf("duplicate grade for response %q", selected[i].ResponseID)
		}
	}
	return selected, nil
}
