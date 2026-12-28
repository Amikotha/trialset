package trialset

import (
	"encoding/json/v2"
	"errors"
	"math"
	"strings"
	"testing"
)

const inputEcho = `{"schema":"trialset/v1","experiment":"demo","revision":"b1","profiles":[{
"id":"p","revision":"r","protocol":"echo/v1","model":"m","max_output":10,
"account":"a","currency":"USD","input_bound":20,"pool":"q","concurrency":1,"rpm":2,"tpm":30}]}`

const inputCase = `{"case_id":"01","messages":[{"role":"user","content":" a\nb "}]}`
const inputKey = `{"case_id":"01","scorer":"exact","revision":"r","reference":""}`

var inputChat = strings.Replace(inputEcho, `"echo/v1"`, `"openai-chat/v1","endpoint_hash":"`+strings.Repeat("a", 64)+`",
"cap":9007199254740993,"input_price":2,"output_price":3,"fee":0,"temperature":0`, 1)

func TestLoadConfigPresence(t *testing.T) {
	cfg, err := LoadConfig(strings.NewReader(inputEcho))
	if err != nil || cfg.Repeats != 1 || cfg.Profiles[0].Temperature != nil {
		t.Fatalf("echo defaults: %+v, %v", cfg, err)
	}
	cfg, err = LoadConfig(strings.NewReader(inputChat))
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Profiles[0]
	if p.Temperature == nil || *p.Temperature != 0 || p.Fee != 0 || p.Cap != 9007199254740993 || p.InputPrice != 2 || p.OutputPrice != 3 {
		t.Fatalf("chat settings changed: %+v", p)
	}
	for _, pair := range [][2]string{
		{`"fee":0,`, ``}, {`"fee":0`, `"fee":null`}, {`"fee":0`, `"fee":0.0`},
		{`"cap":9007199254740993`, `"cap":9223372036854775808`}, {`"input_price":2,`, ``}, {`"output_price":3,`, ``},
		{`"temperature":0`, `"temperature":null`},
		{`"rpm":2`, `"rpm":null`}, {`"rpm":2`, `"rpm":1,"\u0072pm":2`}, {`"rpm":2`, `"RPM":2`},
		{`"rpm":2`, `"rpm":2,"private":"private"`}, {`"rpm":2`, `"rpm":"private"`},
		{`"profiles":`, `"repeats":0,"profiles":`}, {`"profiles":`, `"repeats":null,"profiles":`},
		{`"model":"m"`, `"model":"\ud800"`}, {`"model":"m"`, "\"model\":\"\xff\""},
	} {
		bad := strings.Replace(inputChat, pair[0], pair[1], 1)
		if _, err := LoadConfig(strings.NewReader(bad)); err == nil || strings.Contains(err.Error(), "private") {
			t.Errorf("replacement %q: %v", pair, err)
		}
	}
	for _, bad := range []string{"", "null", inputEcho + "{}",
		strings.Replace(inputEcho, `"rpm":2`, `"rpm":2,"fee":0`, 1),
		strings.Replace(inputEcho, `"rpm":2`, `"rpm":2,"temperature":0`, 1),
		strings.Replace(inputEcho, `"rpm":2`, `"rpm":2,"cap":0,"input_price":0,"output_price":0,"fee":1`, 1)} {
		if _, err := LoadConfig(strings.NewReader(bad)); err == nil {
			t.Errorf("accepted invalid config %q", bad)
		}
	}
}

func TestLoadTemperature(t *testing.T) {
	withTemperature := func(token string) *strings.Reader {
		return strings.NewReader(strings.Replace(inputChat, `"temperature":0`, `"temperature":`+token, 1))
	}
	for token, want := range map[string]float64{
		"0.0e-999": 0, "25e-2": 0.25, "5e-324": math.SmallestNonzeroFloat64,
		"1.99999999999999999": 2, "0.002E+003": 2,
	} {
		got, err := LoadConfig(withTemperature(token))
		if err != nil {
			t.Errorf("temperature %s: %v", token, err)
		} else if temp := got.Profiles[0].Temperature; temp == nil || *temp != want {
			t.Errorf("temperature %s: got %v, want explicit %v", token, temp, want)
		}
	}
	for _, token := range []string{`"2"`, "-1e-999", "1e-999", "2.0000000000000001", "0.020000000000000001E+2", "1e99999999999999999999"} {
		if _, err := LoadConfig(withTemperature(token)); !errors.Is(err, errInputTemperature) {
			t.Errorf("temperature %s: got %v, want %v", token, err, errInputTemperature)
		}
	}
}

func TestLoadRows(t *testing.T) {
	cases, err := LoadCases(strings.NewReader(inputCase + "\r\n" + strings.Replace(inputCase, "01", "02", 1)))
	if err != nil || len(cases) != 2 || cases[0].ID != "01" || cases[0].Messages[0].Content != " a\nb " {
		t.Fatalf("cases: %+v, %v", cases, err)
	}
	keys, err := LoadKeys(strings.NewReader(inputKey + "\n" + strings.Replace(inputKey, "exact", "alt", 1) + "\n"))
	if err != nil || len(keys) != 2 || keys[0].Reference == nil || *keys[0].Reference != "" || keys[1].Scorer != "alt" {
		t.Fatalf("keys: %+v, %v", keys, err)
	}
	for _, bad := range []string{"", "null", inputCase + "\n\n", inputCase + inputCase, inputCase + "\n" + inputCase,
		strings.Replace(inputCase, `"01"`, `1`, 1), strings.Replace(inputCase, `"01"`, `"01","variant":null`, 1),
		strings.Replace(inputCase, `"user"`, `"user","role":"user"`, 1), strings.Replace(inputCase, `"user"`, `"user","extra":0`, 1)} {
		if _, err := LoadCases(strings.NewReader(bad)); err == nil {
			t.Errorf("accepted cases %q", bad)
		}
	}
	for _, bad := range []string{"", "{}", inputKey + "\n" + strings.Replace(inputKey, `"r"`, `"r2"`, 1),
		strings.Replace(inputKey, `""`, `null`, 1), strings.Replace(inputKey, `,"reference":""`, ``, 1),
		strings.Replace(inputKey, `""`, `"","unknown":1`, 1)} {
		if _, err := LoadKeys(strings.NewReader(bad)); err == nil {
			t.Errorf("accepted keys %q", bad)
		}
	}
}

func TestInputLimits(t *testing.T) {
	row := inputCase + strings.Repeat(" ", maxLineBytes-len(inputCase))
	if _, err := LoadCases(strings.NewReader(row + "\r\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCases(strings.NewReader(row + " ")); err == nil {
		t.Fatal("accepted oversized line")
	}
	if _, err := LoadConfig(strings.NewReader(inputEcho + strings.Repeat(" ", maxConfigBytes))); err == nil {
		t.Fatal("accepted oversized config")
	}
	tooMany := `{"jobs":[` + strings.Repeat(`{},`, maxJobs) + `{}]}`
	if _, err := LoadManifest(strings.NewReader(tooMany)); !errors.Is(err, errInputArray) {
		t.Fatalf("expected job limit during decode, got %v", err)
	}
	tooMany = `{"messages":[` + strings.Repeat(`{},`, 128) + `{}]}`
	if _, err := LoadCases(strings.NewReader(tooMany)); !errors.Is(err, errInputArray) {
		t.Fatalf("expected message limit during decode, got %v", err)
	}
}

func TestLoadManifestRecomputes(t *testing.T) {
	cfg, err := LoadConfig(strings.NewReader(inputEcho))
	if err != nil {
		t.Fatal(err)
	}
	_, cases := plannerInputs()
	m := mustPlannerManifest(t, cfg, cases)
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := LoadManifest(strings.NewReader(string(data))); err != nil || got.Jobs[0].Reserve != 0 {
		t.Fatalf("zero-cost manifest: %+v, %v", got, err)
	}
	for _, pair := range [][2]string{
		{`"repeats":1,`, ``}, {`"repeats":1`, `"repeats":0`}, {`,"reserve":0`, ``}, {`"reserve":0`, `"reserve":null`},
		{`"reserve":0`, `"reserve":1`}, {`"fee":0`, `"fee":null`}, {`"rpm":2`, `"rpm":3`}, {m.ID, "changed"},
		{m.Jobs[0].Digest, "changed"}, {`"role":"user"`, `"role":"user","extra":0`},
	} {
		if _, err := LoadManifest(strings.NewReader(strings.Replace(string(data), pair[0], pair[1], 1))); err == nil {
			t.Errorf("accepted manifest change %q", pair)
		}
	}
}
