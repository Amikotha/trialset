package openai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shanthropic/trialset"
)

const (
	fakeKey = "local-credential-123"
	answer  = `{"model":"served","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"  世界\n"}}]}`
)

func profile(t *testing.T, base string) trialset.Profile {
	t.Helper()
	hash, err := EndpointHash(base)
	if err != nil {
		t.Fatal(err)
	}
	return trialset.Profile{Protocol: trialset.Chat, Model: "alias", ServedModel: "served", MaxOutput: 17, EndpointHash: hash}
}

func request() trialset.Request {
	return trialset.Request{Model: "alias", MaxOutput: 17, Messages: []trialset.Message{{Role: "user", Content: "  Hi!\n"}}}
}

func TestEndpoint(t *testing.T) {
	const base = "https://example.test:8443/Api/v1/"
	sum := sha256.Sum256([]byte(base))
	for _, s := range []string{base, "HTTPS://EXAMPLE.TEST:8443/Api/v1", base + "/"} {
		if got, err := EndpointHash(s); err != nil || got != hex.EncodeToString(sum[:]) {
			t.Errorf("endpoint hash %q, %v", got, err)
		}
	}
	for _, s := range []string{"", "http://example.test", "https:///v1/", "https://:443", "https://example.test:66000",
		"https://" + fakeKey + "@example.test/", base + "?key=" + fakeKey, base + "#", base + "?", base + "../", base + "%x" + fakeKey} {
		if got, err := EndpointHash(s); got != "" || err == nil || strings.Contains(err.Error(), fakeKey) {
			t.Error("invalid endpoint accepted or disclosed")
		}
	}
	p := profile(t, base)
	if _, err := New(p, base, fakeKey); err != nil {
		t.Fatal(err)
	}
	if _, err := New(p, base+"other", fakeKey); err == nil {
		t.Error("unplanned endpoint accepted")
	}
	for _, key := range []string{"", " ", fakeKey + "\r\nHeader: ignored"} {
		if _, err := New(p, base, key); err == nil || strings.Contains(err.Error(), fakeKey) {
			t.Error("invalid key accepted or disclosed")
		}
	}
}

func TestCheckProfile(t *testing.T) {
	const base = "https://example.test/v1"
	f := profile(t, base)
	f.Account, f.Temperature = "paid", new(0.5)
	p, err := New(f, base, fakeKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.CheckProfile(f); err != nil {
		t.Fatal(err)
	}
	f.Account = "other"
	if p.CheckProfile(f) == nil {
		t.Fatal("accepted wrong billing account")
	}
}

func mock(t *testing.T, r trialset.Request, handler http.HandlerFunc) trialset.Outcome {
	t.Helper()
	var calls atomic.Int32
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		if req.Method != http.MethodPost || req.URL.RequestURI() != "/v1/chat/completions" ||
			req.Header.Get("Authorization") != "Bearer "+fakeKey || req.Header.Get("Idempotency-Key") != "" ||
			req.Header.Get("OpenAI-Organization") != "" || req.Header.Get("X-Unexpected") != "" {
			t.Error("unexpected request path, method or headers")
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-ID", "req-1")
		handler(w, req)
	}))
	defer s.Close()
	base := s.URL + "/v1"
	f := profile(t, base)
	f.Temperature = r.Temperature
	p, err := newProvider(f, base, fakeKey, s.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	out := p.Generate(t.Context(), r)
	if calls.Load() != 1 {
		t.Fatalf("got %d calls, want one", calls.Load())
	}
	data, err := json.Marshal(out)
	if err != nil || strings.Contains(string(data), fakeKey) || strings.Contains(string(data), "private-data") {
		t.Fatal("outcome includes invalid data or sensitive fields")
	}
	return out
}

func TestChatRequest(t *testing.T) {
	t.Setenv("OPENAI_CUSTOM_HEADERS", "X-Unexpected: inherited")
	t.Setenv("OPENAI_ORG_ID", "inherited")
	t.Setenv("OPENAI_API_KEY", "ignored")
	for _, system := range []bool{true, false} {
		r := request()
		if system {
			r.Messages = append([]trialset.Message{{Role: "system", Content: "Instructions"}}, r.Messages...)
			r.Temperature = new(float64)
		}
		got := mock(t, r, func(w http.ResponseWriter, req *http.Request) {
			var wire struct {
				Model       string             `json:"model"`
				Messages    []trialset.Message `json:"messages"`
				Max         int64              `json:"max_completion_tokens"`
				Temperature *float64           `json:"temperature"`
			}
			if err := json.UnmarshalRead(req.Body, &wire, json.RejectUnknownMembers(true)); err != nil ||
				wire.Model != r.Model || wire.Max != r.MaxOutput || !reflect.DeepEqual(wire.Messages, r.Messages) ||
				!reflect.DeepEqual(wire.Temperature, r.Temperature) {
				t.Error("wire request differs from planned settings")
			}
			io.WriteString(w, strings.TrimSuffix(answer, "}")+`,"metadata":"private-data","usage":{"prompt_tokens":0,"completion_tokens":4,"total_tokens":4}}`)
		})
		if got.Kind != trialset.Accepted || got.Text != "  世界\n" || got.Finish != "stop" || got.ServedModel != "served" ||
			got.RequestID != "req-1" || got.InputTokens == nil || *got.InputTokens != 0 || got.OutputTokens == nil || *got.OutputTokens != 4 {
			t.Errorf("unexpected completion: %+v", got)
		}
	}
}

func TestToolLoop(t *testing.T) {
	const schema = `{"type":"object","properties":{"x":{"const":9007199254740993}}}`
	const call = `{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"x\": 9007199254740993}"}}`
	const response = `{"model":"served","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[` + call + `]}}]}`
	r := request()
	r.Tools = []trialset.ToolSpec{{Name: "lookup", Description: "Find", Parameters: schema, Revision: "private-data"}}
	r.Messages = []trialset.Message{{Role: "system", Content: "Help"}, {Role: "user", Content: "Hi"}, {Role: "assistant", Content: "Hello"}, {Role: "user", Content: "Look"}}
	got := mock(t, r, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, response) })
	want := []trialset.ToolCall{{ID: "call_1", Name: "lookup", Arguments: `{"x": 9007199254740993}`}}
	if got.Kind != trialset.Accepted || got.Finish != "tool_calls" || !reflect.DeepEqual(got.ToolCalls, want) {
		t.Fatalf("tool request: %+v", got)
	}
	next := r
	next.Messages = append(r.Messages, trialset.Message{Role: "assistant", ToolCalls: got.ToolCalls}, trialset.Message{Role: "tool", ToolCallID: got.ToolCalls[0].ID, Content: "found"})
	got = mock(t, next, func(w http.ResponseWriter, req *http.Request) {
		const body = `{"model":"alias","max_completion_tokens":17,"tools":[{"type":"function","function":{"name":"lookup","description":"Find","parameters":` + schema + `}}],"messages":[
			{"role":"system","content":"Help"},{"role":"user","content":"Hi"},{"role":"assistant","content":"Hello"},{"role":"user","content":"Look"},
			{"role":"assistant","content":"","tool_calls":[` + call + `]},{"role":"tool","tool_call_id":"call_1","content":"found"}]}`
		data, err := io.ReadAll(req.Body)
		wire, expected := jsontext.Value(data), jsontext.Value(body)
		order := jsontext.ReorderRawObjects(true)
		if err != nil || wire.Format(order) != nil || expected.Format(order) != nil || !reflect.DeepEqual(wire, expected) {
			t.Error("tool declarations or conversation changed on the wire")
		}
		io.WriteString(w, answer)
	})
	if got.Kind != trialset.Accepted || got.Finish != "stop" || got.Text != "  世界\n" {
		t.Fatalf("final response: %+v", got)
	}
	got = mock(t, r, func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, strings.TrimSuffix(response, "}")+`,"usage":{"prompt_tokens":9223372036854775807,"completion_tokens":1}}`)
	})
	if got.Kind != trialset.Quarantined || got.Code != "invalid_usage" || len(got.ToolCalls) != 0 {
		t.Errorf("overflowing usage: %+v", got)
	}
	for _, tc := range []struct {
		req trialset.Request
		bad string
	}{
		{request(), call}, {next, call}, {r, call + "," + call},
		{r, strings.Replace(call, "call_1", "", 1)},
		{r, strings.Replace(call, "lookup", "other", 1)},
		{r, strings.Replace(call, `9007199254740993}`, `0`, 1)},
		{r, strings.Replace(call, "x", fakeKey, 1)},
		{r, strings.Replace(call, "x", `\\u006c`+fakeKey[1:], 1)},
	} {
		got := mock(t, tc.req, func(w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, strings.Replace(response, call, tc.bad, 1))
		})
		if got.Kind != trialset.Quarantined || len(got.ToolCalls) != 0 {
			t.Errorf("invalid or repeated call: %+v", got)
		}
	}
}

func TestCompletion(t *testing.T) {
	const content = `"content":"  世界\n"`
	for _, tc := range []struct{ name, finish, field, text, refusal string }{
		{"refusal", "stop", `"content":null,"refusal":"No."`, "", "No."},
		{"filtered", "content_filter", `"content":null`, "", ""},
		{"length", "length", `"content":"part","reasoning":"private-data"`, "part", ""},
		{"empty", "stop", `"content":""`, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := strings.NewReplacer("stop", tc.finish, content, tc.field).Replace(answer)
			got := mock(t, request(), func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, body) })
			if got.Kind != trialset.Accepted || got.Text != tc.text || got.Finish != tc.finish || got.Refusal != tc.refusal || got.InputTokens != nil || got.OutputTokens != nil {
				t.Errorf("unexpected outcome: %+v", got)
			}
		})
	}
	got := mock(t, request(), func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, strings.TrimSuffix(answer, "}")+`,"usage":{"prompt_tokens":0,"completion_tokens":null}}`)
	})
	if got.Kind != trialset.Accepted || got.InputTokens == nil || *got.InputTokens != 0 || got.OutputTokens != nil || got.TotalTokens != nil {
		t.Error("missing usage treated as zero")
	}
}

func TestPreserveUsage(t *testing.T) {
	for model, want := range map[string]trialset.Kind{"served": trialset.Accepted, "other": trialset.Quarantined} {
		body := strings.Replace(strings.TrimSuffix(answer, "}"), "served", model, 1) +
			`,"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`
		got := mock(t, request(), func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, body) })
		if got.Kind != want || got.InputTokens == nil || *got.InputTokens != 5 ||
			got.OutputTokens == nil || *got.OutputTokens != 3 || got.TotalTokens == nil || *got.TotalTokens != 8 {
			t.Errorf("model %s: unexpected usage or outcome: %+v", model, got)
		}
	}
}

func TestMalformedSuccess(t *testing.T) {
	change := func(a, b string) string { return strings.Replace(answer, a, b, 1) }
	for name, body := range map[string]string{
		"empty": "", "object": `{}`, "trailing": answer + `{}`, "duplicate": change(`"model"`, `"model":"served","model"`),
		"utf8": change("世界", "\xff"), "empty choices": `{"model":"served","choices":[]}`, "extra choice": change("]", ",null]"),
		"model": change("served", "other"), "index": change(`"index":0`, `"index":null`), "role": change("assistant", "user"),
		"missing": change("content", "irrelevant"), "wrong type": change(`"  世界\n"`, "[]"), "finish": change("stop", "tool_calls"),
		"tool": change(`"role"`, `"tool_calls":[{}],"role"`), "audio": change(`"role"`, `"audio":{},"role"`),
		"embedded error": change(`"model"`, `"error":{"message":"private-data"},"model"`),
		"negative":       change(`"model"`, `"usage":{"prompt_tokens":-1},"model"`),
		"invalid total":  change(`"model"`, `"usage":{"prompt_tokens":8,"total_tokens":7},"model"`),
		"fractional":     change(`"model"`, `"usage":{"completion_tokens":1.0},"model"`),
		"credential":     change("世界", fakeKey),
	} {
		t.Run(name, func(t *testing.T) {
			got := mock(t, request(), func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, body) })
			if got.Kind != trialset.Quarantined || got.RequestID != "req-1" || got.Text != "" || got.Refusal != "" {
				t.Errorf("unexpected outcome: %+v", got)
			}
		})
	}
}

func TestStatus(t *testing.T) {
	const limit = `{"error":{"code":"rate_limit_exceeded","message":"private-data"}}`
	const billing = `{"error":{"type":"insufficient_quota"}}`
	for _, tc := range []struct {
		name   string
		status int
		body   string
		kind   trialset.Kind
		code   string
	}{
		{"rate", 429, limit, trialset.Limited, "rate_limit"},
		{"quota", 429, billing, trialset.Rejected, "billing"},
		{"payment", 402, "private-data", trialset.Rejected, "billing"},
		{"auth", 401, "not JSON", trialset.Rejected, "http_401"},
		{"options", 400, `{"error":{"code":"private-data"}}`, trialset.Rejected, "http_400"},
		{"redirect", 307, answer, trialset.Unknown, "http_307"},
		{"empty success", 204, "", trialset.Quarantined, "http_204"},
		{"gateway", 502, "private-data", trialset.Unknown, "http_502"},
		{"server", 500, billing, trialset.Unknown, "http_500"},
		{"timeout", 408, limit, trialset.Unknown, "http_408"},
		{"ambiguous", 429, `{"error":{"code":"private-data"}}`, trialset.Unknown, "http_429"},
		{"malformed", 429, limit + `{}`, trialset.Unknown, "http_429"},
		{"contradictory", 429, `{"error":{"code":"rate_limit"},"usage":{"completion_tokens":1}}`, trialset.Unknown, "http_429"},
		{"usage before malformed error", 400, `{"usage":{"completion_tokens":8},"error":{"code":123}}`, trialset.Unknown, "http_400"},
		{"choices after malformed error", 402, `{"error":{"type":123},"choices":[{}]}`, trialset.Unknown, "http_402"},
		{"malformed usage", 400, `{"error":{"type":"insufficient_quota"},"usage":8}`, trialset.Unknown, "http_400"},
		{"duplicate", 429, `{"error":{"code":"insufficient_quota","code":"rate_limit"}}`, trialset.Unknown, "http_429"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := mock(t, request(), func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "12")
				w.Header().Set("Retry-After-Ms", "125.5")
				w.Header().Set("X-Request-ID", fakeKey)
				w.Header().Set("Location", "/next")
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			})
			var delay time.Duration
			if tc.status == 429 && tc.kind != trialset.Rejected {
				delay = 125500 * time.Microsecond
			}
			if !reflect.DeepEqual(got, trialset.Outcome{Kind: tc.kind, Code: tc.code, RetryAfter: delay}) {
				t.Errorf("unexpected outcome: %+v", got)
			}
		})
	}
}

func TestDisconnect(t *testing.T) {
	for _, status := range []int{200, 400, 402, 429} {
		got := mock(t, request(), func(w http.ResponseWriter, _ *http.Request) {
			// Even a valid JSON prefix cannot establish a complete result.
			w.Header().Set("Content-Length", "1000")
			w.WriteHeader(status)
			if status == 200 {
				io.WriteString(w, answer)
			} else {
				io.WriteString(w, `{"error":{"code":"rate_limit"}}`)
			}
		})
		if got.Kind != trialset.Unknown || got.RequestID != "req-1" || status == 429 && got.RetryAfter <= 0 {
			t.Errorf("incomplete HTTP %d: %+v", status, got)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	for value, want := range map[string]time.Duration{
		now.Add(time.Hour).Format(http.TimeFormat): time.Hour, now.Add(-time.Second).Format(http.TimeFormat): 0,
		"999999999999999999999": math.MaxInt64, "-5": 0, "bogus": 0, " 12 ": 12 * time.Second,
		"0.25": 250 * time.Millisecond, "1e500": math.MaxInt64, "NaN": 0, "+Inf": 0,
	} {
		headers := http.Header{"Retry-After-Ms": {"-1"}, "Retry-After": {value}}
		if got := retryAfter(headers, now); got != want {
			t.Errorf("%s: got %s, want %s", value, got, want)
		}
	}
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestTransport(t *testing.T) {
	const base = "https://example.test/v1"
	calls := 0
	p, err := newProvider(profile(t, base), base, fakeKey, transportFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		defer req.Body.Close()
		if d, ok := req.Context().Deadline(); !ok || time.Until(d) > time.Minute || req.GetBody != nil {
			t.Error("request is unbounded or replayable")
		}
		return nil, errors.New(fakeKey)
	}))
	if err != nil {
		t.Fatal(err)
	}
	for _, modify := range []func(*trialset.Request){
		func(r *trialset.Request) { r.Model = "other" }, func(r *trialset.Request) { r.MaxOutput++ },
		func(r *trialset.Request) { r.Temperature = new(float64) }, func(r *trialset.Request) { r.Messages = nil },
		func(r *trialset.Request) { r.Messages[0].Role = "assistant" },
		func(r *trialset.Request) { r.Tools = []trialset.ToolSpec{{Name: "lookup", Parameters: `[]`}} },
		func(r *trialset.Request) {
			r.Tools = []trialset.ToolSpec{{Name: "lookup", Parameters: `{}`}}
			r.Messages = append(r.Messages, trialset.Message{Role: "assistant", ToolCalls: []trialset.ToolCall{{ID: "call_1", Name: "lookup", Arguments: `{}`}}},
				trialset.Message{Role: "tool", ToolCallID: "other"})
		},
	} {
		r := request()
		modify(&r)
		if got := p.Generate(t.Context(), r); got.Kind != trialset.Rejected || calls != 0 {
			t.Fatal("request drift was not rejected before dispatch")
		}
	}
	if got := p.Generate(t.Context(), request()); !reflect.DeepEqual(got, trialset.Outcome{Kind: trialset.Unknown, Code: "transport"}) || calls != 1 {
		t.Error("uncertain transport error was retried or leaked")
	}
}

func TestCancellationDuringBody(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		io.Copy(io.Discard, req.Body)
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		cancel()
		<-req.Context().Done()
	}))
	defer s.Close()
	p, err := newProvider(profile(t, s.URL), s.URL, fakeKey, s.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Generate(ctx, request()); got.Kind != trialset.Unknown {
		t.Errorf("cancellation: %+v", got)
	}
}
