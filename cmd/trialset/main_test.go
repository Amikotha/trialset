package main

import (
	"bytes"
	"encoding/json/v2"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shanthropic/trialset"
	"github.com/shanthropic/trialset/provider/openai"
	"github.com/shanthropic/trialset/score"
	"github.com/shanthropic/trialset/store/sqlite"
)

func invoke(t *testing.T, want int, command string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	got := cli(t.Context(), strings.Fields(command), &stdout, &stderr)
	if got != want || strings.Contains(stdout.String()+stderr.String(), "fake-secret") {
		t.Fatalf("%s: exit %d, want %d; stdout %q, stderr %q", command, got, want, stdout.String(), stderr.String())
	}
	if want == invalid || want == failure {
		if stdout.Len() != 0 || stderr.Len() == 0 {
			t.Fatalf("%s: expected diagnostic only, got %q, %q", command, stdout.String(), stderr.String())
		}
		return stderr.String()
	}
	var object map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &object); err != nil || len(object) == 0 || stderr.Len() > 0 {
		t.Fatalf("%s: expected JSON only, got %q, %q", command, stdout.String(), stderr.String())
	}
	return stdout.String()
}

const (
	planArgs  = "plan -config cfg.json -cases cases.jsonl -out plan.json"
	stateArgs = " -plan plan.json -db state.db"
	scoreArgs = "score" + stateArgs + " -keys keys.jsonl -revision v1"
	baseURL   = "https://example.invalid/v1"
)

func echoProfile() trialset.Profile {
	return trialset.Profile{ID: "local", Protocol: trialset.Echo, Model: "example", Revision: "v1",
		Account: "local", Pool: "local", Currency: "USD", Concurrency: 1, RPM: 1, TPM: 500, MaxOutput: 20, InputBound: 100}
}

func chatProfile(t *testing.T) trialset.Profile {
	t.Helper()
	hash, err := openai.EndpointHash(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	p := echoProfile()
	p.ID, p.Protocol, p.EndpointHash = "demo-a.b", trialset.Chat, hash
	p.Account, p.Pool, p.Cap, p.InputPrice, p.OutputPrice = "test", "test", 500, 1, 1
	return p
}

func fixture(t *testing.T, profiles ...trialset.Profile) trialset.Manifest {
	t.Helper()
	t.Chdir(t.TempDir())
	config, err := json.Marshal(trialset.Config{Schema: trialset.Schema, Experiment: "test", Revision: "v1", Profiles: profiles, Repeats: 1})
	if err != nil {
		t.Fatal(err)
	}
	for file, data := range map[string]string{
		"cfg.json":    string(config),
		"cases.jsonl": `{"case_id":"one","messages":[{"role":"user","content":"answer"}]}`,
		"keys.jsonl":  `{"case_id":"one","revision":"k1","scorer":"exact","reference":"different"}`,
	} {
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	invoke(t, success, planArgs)
	m, err := load("plan.json", trialset.LoadManifest)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestPreflightBeforeOpeningStore(t *testing.T) {
	m := fixture(t, echoProfile())
	invoke(t, failure, planArgs)
	invoke(t, invalid, "run"+stateArgs+" -allow-paid -init-db")
	invoke(t, invalid, "score"+stateArgs+" -keys keys.jsonl -revision https://fake-secret.invalid")
	invoke(t, invalid, "export"+stateArgs+" -out snapshot -revision "+strings.Repeat("a", 257))
	if err := os.WriteFile("keys.jsonl", []byte(`{"case_id":"other","revision":"k1","scorer":"exact","reference":"fake-secret"}`), 0600); err != nil {
		t.Fatal(err)
	}
	invoke(t, invalid, scoreArgs)
	invoke(t, invalid, "export"+stateArgs+" -out snapshot -keys keys.jsonl -revision v1")
	invoke(t, invalid, "resolve"+stateArgs+" -job other -attempt 1 -cost 0 -reason verified -evidence ticket")
	invoke(t, invalid, "resolve"+stateArgs+" -job "+m.Jobs[0].ID+" -attempt 4 -cost 0 -reason verified -evidence ticket")
	invoke(t, invalid, "resume"+stateArgs+" -account other -reason verified")
	invoke(t, invalid, "resume"+stateArgs+" -account local -profile other -reason verified")
	invoke(t, failure, "resume"+stateArgs+" -account local -reason verified")
	if _, err := os.Stat("state.db"); !os.IsNotExist(err) {
		t.Fatalf("preflight touched the database: %v", err)
	}
}

func TestOfflineScoringAndView(t *testing.T) {
	other := echoProfile()
	other.ID, other.Pool = "other", "other"
	fixture(t, echoProfile(), other)
	const keys = `{"case_id":"one","revision":"k1","scorer":"casefold","reference":"ANSWER"}
{"case_id":"one","revision":"k1","scorer":"tool_sequence","reference":"invalid"}`
	if err := os.WriteFile("multi.jsonl", []byte(keys), 0600); err != nil {
		t.Fatal(err)
	}
	const multi = "score" + stateArgs + " -keys multi.jsonl -revision v1"
	if got := invoke(t, incomplete, multi); !strings.Contains(got, `"missing":4`) {
		t.Fatal(got)
	}
	invoke(t, success, "run"+stateArgs)
	if got := invoke(t, incomplete, multi); strings.TrimSpace(got) != `{"graded":2,"missing":0,"total":4,"ungraded":2}` {
		t.Fatal(got)
	}
	const selected = "export" + stateArgs + " -out selected -keys keys.jsonl -revision v1"
	invoke(t, failure, selected) // No saved exact grades yet.
	invoke(t, success, scoreArgs)
	invoke(t, success, selected)
	invoke(t, success, "export"+stateArgs+" -out history")
	for dir, want := range map[string]int{"selected": 2, "history": 6} {
		data, err := os.ReadFile(dir + "/grades.jsonl")
		if err != nil || bytes.Count(data, []byte("\n")) != want {
			t.Fatalf("%s: expected %d grades, got %q (%v)", dir, want, data, err)
		}
	}
	invoke(t, success, "view -dir selected -out report.html")
	invoke(t, failure, "view -dir selected -out report.html")
}

func TestExportCustomScorer(t *testing.T) {
	m := fixture(t, echoProfile())
	const key = `{"case_id":"one","revision":"k1","scorer":"custom","reference":"answer"}`
	if err := os.WriteFile("keys.jsonl", []byte(key), 0600); err != nil {
		t.Fatal(err)
	}
	invoke(t, invalid, scoreArgs)
	invoke(t, success, "run"+stateArgs)
	keys, err := load("keys.jsonl", trialset.LoadKeys)
	if err != nil {
		t.Fatal(err)
	}
	s, err := sqlite.OpenExisting("state.db")
	if err != nil {
		t.Fatal(err)
	}
	_, err = trialset.Score(t.Context(), s, m, keys, "v1", map[string]trialset.Scorer{"custom": score.Exact})
	if closeErr := s.Close(); err != nil || closeErr != nil {
		t.Fatalf("score: %v; close: %v", err, closeErr)
	}
	invoke(t, success, "export"+stateArgs+" -out selected -keys keys.jsonl -revision v1")
}

func TestRunStoppedIsIncomplete(t *testing.T) {
	fixture(t, echoProfile())
	// Echo has no token usage, so it must stop before the follow-up.
	const c = `{"case_id":"one","messages":[{"role":"user","content":"answer"}],"follow_ups":["again"],"token_limit":1}`
	if err := os.WriteFile("cases.jsonl", []byte(c), 0600); err != nil {
		t.Fatal(err)
	}
	invoke(t, success, strings.Replace(planArgs, "plan.json", "limited.json", 1))
	if got := invoke(t, incomplete, "run -plan limited.json -db state.db"); !strings.Contains(got, `"completed":1`) || !strings.Contains(got, `"stopped":[{`) {
		t.Fatal(got)
	}
}

func TestResumeOnlyUnpausesProfile(t *testing.T) {
	m := fixture(t, echoProfile())
	invoke(t, success, "status"+stateArgs)
	s, err := sqlite.OpenExisting("state.db")
	if err != nil {
		t.Fatal(err)
	}
	job := m.Jobs[0].ID
	claim, err := s.Claim(t.Context(), m.ID, job, time.Now())
	if err == nil {
		err = s.Finish(t.Context(), job, claim.Attempt, trialset.Outcome{Kind: trialset.Rejected}, time.Now())
	}
	if closeErr := s.Close(); closeErr != nil || err != nil {
		t.Fatalf("pause profile: %v; close: %v", err, closeErr)
	}
	const resume = "resume" + stateArgs + " -account local -profile local -reason fake-secret"
	invoke(t, success, resume)
	invoke(t, failure, resume) // No longer paused.
	if got := invoke(t, success, "status"+stateArgs); !strings.Contains(got, `"blocked":1`) {
		t.Fatal(got)
	}
}

func TestPaidGuard(t *testing.T) {
	m := fixture(t, chatProfile(t))
	t.Setenv("TRIALSET_DEMO_A_B_BASE_URL", "https://fake-secret.invalid/v1")
	t.Setenv("TRIALSET_DEMO_A_B_API_KEY", "fake-secret")
	if out := invoke(t, invalid, "run"+stateArgs); !strings.Contains(out, "-allow-paid") {
		t.Fatal(out)
	}
	if out := invoke(t, invalid, "run"+stateArgs+" -allow-paid"); !strings.Contains(out, "TRIALSET_DEMO_A_B_BASE_URL") {
		t.Fatal(out)
	}
	invoke(t, invalid, "run"+stateArgs+" -allow-paid -init-db")
	if _, err := os.Stat("state.db"); !os.IsNotExist(err) {
		t.Fatalf("paid preflight touched the database: %v", err)
	}
	p := m.Config.Profiles[0]
	p.ID = "DEMO_A-b"
	if _, err := runProviders(append(m.Config.Profiles, p), true); err == nil || !strings.Contains(err.Error(), "share") {
		t.Fatalf("expected environment collision, got %v", err)
	}
}

func TestMixedPlanRequiresExplicitLedgerCreation(t *testing.T) {
	chat := chatProfile(t)
	chat.Cap = 1 // Below one reservation: no dispatch.
	m := fixture(t, echoProfile(), chat)
	t.Setenv("TRIALSET_DEMO_A_B_BASE_URL", "")
	t.Setenv("TRIALSET_DEMO_A_B_API_KEY", "")
	resolve := "resolve" + stateArgs + " -job " + m.Jobs[1].ID + " -attempt 1 -cost 0 -reason verified -evidence ticket -no-generation -retry"
	for _, cmd := range []string{"status" + stateArgs, scoreArgs, "export" + stateArgs + " -out snapshot", resolve} {
		invoke(t, failure, cmd)
		if _, err := os.Stat("state.db"); !os.IsNotExist(err) {
			t.Fatalf("%s created a ledger: %v", cmd, err)
		}
	}

	t.Setenv("TRIALSET_DEMO_A_B_BASE_URL", baseURL)
	t.Setenv("TRIALSET_DEMO_A_B_API_KEY", "fake-secret")
	const run = "run" + stateArgs + " -allow-paid"
	invoke(t, failure, run)
	if _, err := os.Stat("state.db"); !os.IsNotExist(err) {
		t.Fatalf("created a ledger without -init-db: %v", err)
	}
	invoke(t, incomplete, run+" -init-db")
	invoke(t, failure, run+" -init-db")
	if out := invoke(t, incomplete, run); !strings.Contains(out, `"completed":1`) || !strings.Contains(out, `"reason":"budget"`) {
		t.Fatal(out)
	}
	t.Setenv("TRIALSET_DEMO_A_B_API_KEY", "")
	if out := invoke(t, incomplete, scoreArgs); !strings.Contains(out, `"graded":1`) || !strings.Contains(out, `"missing":1`) {
		t.Fatal(out)
	}
}

func TestEndpointAndRedaction(t *testing.T) {
	if out := invoke(t, success, "endpoint -url https://example.invalid/v1"); !strings.Contains(out, "endpoint_hash") || strings.Contains(out, "example.invalid") {
		t.Fatal(out)
	}
	invoke(t, invalid, "endpoint -url https://user:fake-secret@example.invalid/v1")
	invoke(t, invalid, "run -timeout=fake-secret")
	invoke(t, invalid, "run -api-key=fake-secret")
}
