# Trialset

Trialset is a Go library and command-line tool for evaluating models and tool-using agents. Freeze a conversation, run it against one or more profiles and score the saved transcript with multiple rules. Inspect results in a self-contained HTML report. Changing a local scoring rule costs zero additional generations.

**Development preview.** Runs on one machine with one active coordinator per database. Includes an offline echo provider and an HTTPS adapter for OpenAI-compatible Chat Completions. Check a provider's model IDs, response format and billing rules before using it with a paid account.

## Try it offline

Use Go 1.27.5 from the repository root. Building downloads the pinned Go dependencies. The example itself needs no network or API key.

```sh
go build -trimpath -o trialset ./cmd/trialset
./trialset plan -config examples/offline/config.json -cases examples/offline/cases.jsonl -out plan.json
./trialset run -plan plan.json -db trialset.db
./trialset status -plan plan.json -db trialset.db
./trialset score -plan plan.json -db trialset.db -keys examples/offline/keys.jsonl -revision v1
./trialset export -plan plan.json -db trialset.db -keys examples/offline/keys.jsonl -revision v1 -out export
./trialset view -dir export -out results.html
```

On Windows, use `-o trialset.exe` and `./trialset.exe`. Start in a fresh directory for output or choose unused paths. Keep the database to resume work.

Open `results.html` in a browser. Filter jobs by model, status or score. Select a job to inspect the conversation, grades, individual attempts and metadata. Use **J/K** to step through jobs and **/** to search. Everything is embedded, including private inputs and outputs. No server or internet connection is required.

For a complete tool-using example, follow [Offline dialogue and tools](examples/dialogue/README.md). It runs three conversations and six grading decisions. The [agent guide](docs/agents.md) shows how to add tools and drive follow-up turns from Go.

The echo provider returns each user message verbatim. Look in `export/grades.jsonl` for scores **1, 0, 1**. Case `02` says `zürich`; its key says `Zürich`. Match the grade's `response_id` to `export/evidence.jsonl` to inspect the answer. Run the same `run` command again: all three jobs already have answers. To try a case-insensitive rule, run `go run ./examples/custom`. It scores a single saved answer twice and prints `v1: 0` and `v2: 1`.

## Use the Go API

[`examples/custom/main.go`](examples/custom/main.go) is a complete application using public imports. A caller supplies a provider per profile ID and a scorer per key's `scorer` ID. Only `Run` needs providers.

```go
manifest, err := trialset.Plan(config, cases)
if err != nil { return err }
db, err := sqlite.Open("answers.db")
if err != nil { return err }
defer db.Close()

report, err := trialset.Run(ctx, db, manifest, map[string]trialset.Provider{
    "local": echo.Provider{},
}, trialset.RunOptions{Workers: 2, Tools: trialset.BuiltinTools()})
if err != nil { return err }
if report.Completed != report.Total {
    return fmt.Errorf("missing answers: %v", report.Missing)
}
if len(report.Stopped) != 0 || len(report.Unsettled) != 0 {
    return fmt.Errorf("stopped: %v, unsettled: %v", report.Stopped, report.Unsettled)
}
```

Use `Status` to check missing answers, stopped trajectories and unsettled costs independently. `Score` runs trusted local callbacks. `Export` preserves grade history. `ExportSelected` requires a complete set of matching keys, verifies each decision and writes statistics. `Resolve` records an operator's decision about a specific attempt. See [inputs, accounting and recovery](docs/operations.md) for file formats, usage-based limits and failure policy.

For paid use, call `sqlite.Create` once for a new ledger, then `sqlite.OpenExisting` on every resume. Check `manifest.Estimates()` before running. Built-in providers check their profile binding. Custom providers must handle cancellation, perform at most one generation per call, and return sanitized outcomes. Implement `CheckProfile(trialset.Profile) error` to reject an incorrect binding before work starts.

## Development

```sh
go mod verify
go mod tidy -diff
go vet ./...
go test -count=1 ./...
go test -race ./...
```

The normal build supports `CGO_ENABLED=0`; the race detector needs cgo and a supported C compiler. Tests use synthetic inputs, temporary databases, subprocesses and loopback servers. No live model account is required. SQLite exports include `metadata.json` with build and evaluation provenance. Preserve the exact executable, original keys and plan when reproducing a run.

The design draws on [Inspect AI's offline scoring workflow](https://inspect.aisi.org.uk/scoring-workflow.html), [Promptfoo's rate-limit handling](https://github.com/promptfoo/promptfoo/tree/main/src/scheduler) and the dataset conventions of [lm-evaluation-harness](https://github.com/EleutherAI/lm-evaluation-harness). Trialset uses its own formats and implementation.

[MIT license](LICENSE) · [Third-party notices](THIRD_PARTY_NOTICES.txt) · [Changelog](CHANGELOG.md)
