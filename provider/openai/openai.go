// Package openai implements non-streaming Chat Completions.
package openai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	sdk "github.com/openai/openai-go/v4"
	"github.com/openai/openai-go/v4/option"
	"github.com/shanthropic/trialset"
)

// Provider is safe for concurrent use. Construct it with New.
type Provider struct {
	profile trialset.Profile
	chat    sdk.ChatCompletionService
	hasKey  func(string) bool
}

var _ trialset.Provider = (*Provider)(nil)

// EndpointHash identifies the HTTPS API base (including the version path).
// The host is lowercased and the base ends in one slash.
func EndpointHash(baseURL string) (string, error) {
	base, err := normalize(baseURL)
	if err != nil {
		return "", err
	}
	return hashBase(base), nil
}

func hashBase(base string) string {
	sum := sha256.Sum256([]byte(base))
	return hex.EncodeToString(sum[:])
}

func normalize(base string) (string, error) {
	invalid := errors.New("openai: invalid HTTPS base URL")
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		strings.ContainsAny(base, "?#\\") || strings.HasSuffix(u.Host, ":") {
		return "", invalid
	}
	if u.Port() != "" {
		if port, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || port == 0 {
			return "", invalid
		}
	}
	// Relative SDK paths would silently resolve away dot segments.
	for part := range strings.SplitSeq(u.Path, "/") {
		if part == "." || part == ".." {
			return "", invalid
		}
	}
	u.Host = strings.ToLower(u.Host)
	return strings.TrimRight(u.String(), "/") + "/", nil
}

// New binds a validated Chat profile to its pinned endpoint and explicit key.
func New(p trialset.Profile, baseURL, apiKey string) (*Provider, error) {
	return newProvider(p, baseURL, apiKey, http.DefaultTransport)
}

func newProvider(p trialset.Profile, baseURL, apiKey string, transport http.RoundTripper) (*Provider, error) {
	base, err := normalize(baseURL)
	if err != nil {
		return nil, err
	}
	if hashBase(base) != p.EndpointHash || p.Protocol != trialset.Chat || strings.TrimSpace(p.Model) == "" ||
		!utf8.ValidString(p.Model) || p.MaxOutput <= 0 {
		return nil, errors.New("openai: incompatible profile or endpoint")
	}
	if p.Temperature != nil {
		t := *p.Temperature
		if !(t >= 0 && t <= 2) {
			return nil, errors.New("openai: invalid temperature")
		}
		p.Temperature = &t
	}
	if apiKey == "" || strings.IndexFunc(apiKey, func(r rune) bool { return r < '!' || r > '~' }) >= 0 {
		return nil, errors.New("openai: invalid API key")
	}
	client := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	chat := sdk.NewChatCompletionService(option.WithBaseURL(base), option.WithAPIKey(apiKey),
		option.WithHTTPClient(client), option.WithMaxRetries(0), option.WithMiddleware(singleAttempt))
	return &Provider{profile: p, chat: chat, hasKey: func(s string) bool { return strings.Contains(s, apiKey) }}, nil
}

// CheckProfile verifies that the entire planned profile matches the one bound by New.
func (p *Provider) CheckProfile(profile trialset.Profile) error {
	if p == nil || p.hasKey == nil || !reflect.DeepEqual(p.profile, profile) {
		return errors.New("openai: provider profile mismatch")
	}
	return nil
}

func singleAttempt(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
	req.GetBody = nil // The transport must not replay this POST.
	res, err := next(req)
	if res != nil && res.Body != nil {
		// The SDK reads error bodies itself. Bound both paths before decoding.
		res.Body = http.MaxBytesReader(nil, res.Body, 16<<20)
	}
	return res, err
}

// Generate sends at most one POST. A caller deadline can shorten the one-minute
// limit. Response bodies are limited to 16 MiB after decompression.
func (p *Provider) Generate(ctx context.Context, r trialset.Request) trialset.Outcome {
	chat := p.prepare(r)
	if chat == nil {
		return trialset.Outcome{Kind: trialset.Rejected, Code: "request_mismatch"}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	// Read the original bytes: the SDK's typed result can lose duplicate names,
	// missing fields, and the distinction between zero and absent usage.
	var res *http.Response
	_, err := p.chat.New(ctx, chat.params, option.WithResponseBodyInto(&res))
	out := trialset.Outcome{Kind: trialset.Unknown, Code: "transport"}
	if res == nil {
		return out
	}
	defer res.Body.Close()
	id := res.Header.Get("X-Request-ID")
	if identifier.MatchString(id) && !p.hasKey(id) {
		out.RequestID = id
	}
	if err != nil || res.StatusCode != http.StatusOK {
		// Only an API error confirms that the SDK read and restored the
		// complete error body. A disconnect can still leave us with headers.
		if _, apiError := errors.AsType[*sdk.Error](err); err == nil || apiError && res.StatusCode >= 400 {
			out.Kind, out.Code = classify(res)
		}
		// A 429 can justify slowing the pool even when replay is unsafe.
		if res.StatusCode == http.StatusTooManyRequests && out.Kind != trialset.Rejected {
			out.RetryAfter = retryAfter(res.Header, time.Now())
			if out.Kind == trialset.Unknown && out.RetryAfter == 0 {
				out.RetryAfter = time.Second
			}
		}
		return out
	}
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return out
	}
	return p.decode(body, out.RequestID, chat)
}
