# Trialset

Trialset is a Go library and CLI for evaluating language models and tool-using agents. It saves each response in SQLite so you can change a scoring rule, correct an answer key, or inspect a failed tool call without sending the prompt again.

Runs stay on one machine. Use [Echo](provider/echo) for offline tests or connect an [OpenAI-compatible Chat Completions endpoint](docs/operations.md#configure-chat-completions) over HTTPS.

[Go reference](https://pkg.go.dev/github.com/Amikotha/trialset) · [Agent guide](docs/agents.md) · [Operations](docs/operations.md) · [Releases](https://github.com/Amikotha/trialset/releases)

## Install

Use Go 1.27 or later. The CLI builds without cgo.

```sh
go install github.com/Amikotha/trialset/cmd/trialset@v0.1.0
```

For the library, run `go get github.com/Amikotha/trialset@v0.1.0` in your Go module.

## Score the same answers twice

Should `zürich` count as a match for `Zürich`? Try both rules on the same three responses. This example uses Echo, which returns the text you send it. You don't need an API key.

```sh
git clone --depth 1 --branch v0.1.0 https://github.com/Amikotha/trialset.git
cd trialset
trialset plan -config examples/offline/config.json -cases examples/offline/cases.jsonl -out plan.json
trialset run -plan plan.json -db trialset.db
```

The plan fixes the prompts, model settings and repeat count. The database holds the answers. Both scoring passes read that database:

```sh
trialset score -plan plan.json -db trialset.db -keys examples/offline/keys.jsonl -revision v1
trialset score -plan plan.json -db trialset.db -keys examples/offline/casefold.jsonl -revision v1
trialset export -plan plan.json -db trialset.db -out export
trialset view -dir export -out results.html
```

Open `results.html` and select case `02`. The two grades point to the same response.

| Case | Response | Reference | `exact` | `casefold` |
| --- | --- | --- | ---: | ---: |
| 01 | Zürich | Zürich | 1 | 1 |
| 02 | zürich | Zürich | 0 | 1 |
| 03 | 東京 | 東京 | 1 | 1 |

The report is a single HTML file. Press `/` to search and `J` or `K` to move between cases. **Keep reports private:** they embed the prompts, answers, tool exchanges and run metadata.

## Run your own evaluation

Start with [the example files](examples/offline). A **profile** describes a model, its generation settings and its budget. Trialset runs every case once per profile per repeat. Cases and answer keys live in separate JSON Lines files, joined by `case_id`.

```json
{"case_id":"capital","messages":[{"role":"user","content":"What is the capital of Peru? Reply with the city name only."}]}
```

```json
{"case_id":"capital","revision":"v1","scorer":"exact","reference":"Lima"}
```

Use one row per scorer in the key file. The built-in scorers are `exact`, `casefold`, `contains`, `nonempty` and `tool_sequence`. For example, you can grade a calculation and separately check whether the agent called the expected tools in order.

- [Dialogue and tools](examples/dialogue/README.md) runs three conversations, including a calculation and a string reversal. Each case has two scorers.
- [Custom scoring in Go](examples/custom/main.go) changes the implementation of a scorer between revisions. Run it with `go run ./examples/custom`.
- [Agent controllers](docs/agents.md#custom-go-controllers) choose the next user message from the transcript. Tool callbacks run in your process with its permissions.

### Resume a run

Run `trialset status -plan plan.json -db trialset.db` to check progress. Repeat the original `run` command with the same plan and database to continue eligible jobs. Only one coordinator can use a database at a time.

A response can be complete while its charge is still unknown. Check `unsettled` separately. After a timeout, Trialset holds the estimated charge and blocks the job until you [reconcile the attempt](docs/operations.md#recovery).

For paid runs, [configure prices, quotas and a spending cap](docs/operations.md#money-and-quotas) before using `-allow-paid`. The default policy reserves the estimated cost before each request. With `limit_mode: "usage"`, the request that crosses the threshold and any requests already in flight can take you over budget.

### Export a result you can compare

The example above exports the full grade history. To compute a mean for one rule and key set, select them explicitly:

```sh
trialset export -plan plan.json -db trialset.db -keys examples/offline/keys.jsonl -revision v1 -out private/exact
```

This export requires a grade for every expected decision. `summary.json` reports the mean and standard error for each profile and scorer. Trialset averages repeats within each case first, so each case has equal weight. See [scores, evidence and provenance](docs/operations.md#scores-evidence-and-provenance) for the file formats.

## Development

```sh
go mod verify
go mod tidy -diff
go vet ./...
go test ./...
```

Tests use temporary databases and local HTTP servers. To run `go test -race ./...`, enable cgo and install a supported C compiler.

[MIT license](LICENSE) · [Changelog](CHANGELOG.md)
