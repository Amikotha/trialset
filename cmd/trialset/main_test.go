package main

import (
	"bytes"
	"encoding/json/v2"
	"os"
	"strings"
	"testing"

	"github.com/shanthropic/trialset"
	"github.com/shanthropic/trialset/provider/openai"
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

func TestEndpointAndRedaction(t *testing.T) {
	if out := invoke(t, success, "endpoint -url https://example.invalid/v1"); !strings.Contains(out, "endpoint_hash") || strings.Contains(out, "example.invalid") {
		t.Fatal(out)
	}
	invoke(t, invalid, "endpoint -url https://user:fake-secret@example.invalid/v1")
	invoke(t, invalid, "run -timeout=fake-secret")
	invoke(t, invalid, "run -api-key=fake-secret")
}
