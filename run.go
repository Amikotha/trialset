package trialset

import (
	"time"

	"golang.org/x/time/rate"
)

// RunOptions controls local dispatch. Zero values select the defaults.
type RunOptions struct {
	Workers int              // Maximum simultaneous calls across all pools (default 1).
	Timeout time.Duration    // Deadline per provider call (default one minute).
	MaxWait time.Duration    // Longest single idle wait before returning (default 30s).
	Tools   map[string]Tool  `json:"-"` // Only explicitly declared tools can be invoked.
	Agents  map[string]Agent `json:"-"` // Optional custom dialogue controllers.
}

const runSaveTimeout = 10 * time.Second

type runQueue struct {
	profile   Profile
	provider  Provider
	jobs      []Job
	lastStart time.Time
	denial    Claim
	checked   int // relevant finishes when the claim was denied
}

type runPool struct {
	queues   []*runQueue
	next     int
	active   int
	finished int
	limit    int
	pace     *rate.Limiter
	cooldown time.Time
	reason   string
}

type runResult struct {
	pool     *runPool
	queue    *runQueue
	job      Job
	attempt  int
	try      int
	turns    []Turn
	stageErr error
	out      Outcome
}

type runner struct {
	RunOptions
	store           Store
	id              string
	cases           map[string]Case
	turns           map[string][]Turn
	pools           []*runPool
	next            int
	active          int
	finished        int
	accountFinishes map[string]int
	denied          map[string]string
	results         chan runResult
}
