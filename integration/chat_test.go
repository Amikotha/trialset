package integration_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	ts "github.com/shanthropic/trialset"
	"github.com/shanthropic/trialset/provider/openai"
	"github.com/shanthropic/trialset/store/sqlite"
)

// Exercise the SDK, scheduler, ledger and restart path together. The test
// process uses the loopback server's trust roots only during client creation.
func TestChatRestart(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		kind   ts.Kind
		cost   int64 // -1 denotes an unresolved charge
	}{
		{"success", 200, `{"model":"echo","choices":[{"index":0,"message":{"role":"assistant","content":"wrong"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`, ts.Accepted, 8},
		{"refusal", 200, `{"model":"echo","choices":[{"index":0,"message":{"role":"assistant","refusal":"declined"},"finish_reason":"stop"}]}`, ts.Accepted, -1},
		{"rate", 429, `{"error":{"code":"rate_limit_exceeded"}}`, ts.Limited, 0},
		{"malformed", 200, `{}`, ts.Quarantined, -1},
		{"ambiguous", 502, `{}`, ts.Unknown, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer trialset-local-key" {
					t.Error("unexpected route or credentials")
				}
				w.Header().Set("Content-Type", "application/json")
				if tc.status == 429 {
					w.Header().Set("Retry-After", "120")
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			base := server.URL + "/v1/"
			original := paidFixture(t)
			p := &original.Config.Profiles[0]
			p.EndpointHash = must(openai.EndpointHash(base))
			m := must(ts.Plan(original.Config, original.Cases))
			provider := func() *openai.Provider {
				previous := http.DefaultTransport
				defer func() { http.DefaultTransport = previous }()
				http.DefaultTransport = server.Client().Transport
				return must(openai.New(*p, base, "trialset-local-key"))
			}()
			path := filepath.Join(t.TempDir(), "chat.db")
			for run := range 2 {
				db := must(sqlite.Open(path))
				report, err := ts.Run(t.Context(), db, m, map[string]ts.Provider{p.ID: provider}, ts.RunOptions{MaxWait: time.Millisecond})
				if err != nil {
					db.Close()
					t.Fatal(err)
				}
				e := must(db.Evidence(t.Context(), m.ID))[0]
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				if calls.Load() != 1 || e.Attempt != 1 || e.Outcome == nil || e.Outcome.Kind != tc.kind || (report.Completed == 1) != (tc.kind == ts.Accepted) {
					t.Fatalf("calls=%d, evidence=%+v, report=%+v", calls.Load(), e, report)
				}
				if tc.name == "success" && (e.Outcome.TotalTokens == nil || *e.Outcome.TotalTokens != 6) {
					t.Fatalf("run %d: expected 6 total tokens in persisted evidence", run+1)
				}
				if tc.kind == ts.Limited && (report.Pending != 1 || e.Outcome.RetryAfter != 120*time.Second) {
					t.Fatalf("run %d: pending=%d, persisted retry delay=%s", run+1, report.Pending, e.Outcome.RetryAfter)
				}
				b := report.Balances[0]
				if tc.cost < 0 {
					if b.Held != m.Jobs[0].Reserve || b.Settled != 0 || e.Cost != nil {
						t.Fatalf("lost hold: %+v", b)
					}
				} else if b.Held != 0 || b.Settled != tc.cost || e.Cost == nil || *e.Cost != tc.cost {
					t.Fatalf("wrong charge: %+v", b)
				}
			}
		})
	}
}
