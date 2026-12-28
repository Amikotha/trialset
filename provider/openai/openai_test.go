package openai

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"net/http"
	"strings"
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
