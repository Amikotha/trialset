# Running an evaluation

## Inputs and identity

Start with the [offline files](../examples/offline/). Keep private inputs, keys and exports under `private/` or another access-controlled, ignored directory. The database and exports contain **plain text**, including prompts, generated answers and possibly sensitive provider identifiers. Don't commit or publish them by default. Use a local disk, one canonical path, and one database for all work sharing a budget. Avoid network filesystems, synced folders and aliases. Close the database before copying it and preserve any SQLite sidecars.

Reserve the database filename and its `.lock`, `-wal`, `-shm` and `-journal` sidecars. Keep plans, keys and export directories separate from these paths. The CLI checks for collisions before opening the database, including resolvable links.

- **Config**: one UTF-8 JSON object with `schema: "trialset/v1"`, `experiment`, `revision`, `repeats` and `profiles`. Give unrelated experiments different IDs. Use stable profile IDs and revisions. Keep account, pool and endpoint identities consistent across runs.
- **Cases**: UTF-8 JSON Lines, one unique string `case_id` per row. Use an optional `system` message followed by alternating `user` and `assistant` messages ending in a `user` turn. See [dialogues and agents](agents.md) for `follow_ups`, `tools`, custom agents and turn limits. Every case runs against every profile for each repeat. The optional `group_id` and `variant` labels are part of the job ID. Changing either can incur new charges even if the messages stay the same. Whitespace and Unicode are significant.
- **Keys**: separate JSON Lines containing `case_id`, key `revision`, `scorer` and string `reference`. Supply at least one key per case, including unanswered cases, and at most one per `(case_id, scorer)`. A scoring failure produces an ungraded row with a null score. A missing answer stays in evidence without a fabricated grade.
- **Revisions**: use the same plan to resume. For new cases, create a new plan with a new config revision and include the earlier cases for a cumulative evaluation. Unchanged jobs in the same experiment reuse saved work. Use a fresh key revision when editing a reference and a fresh `score -revision` when editing a rule. Export all revisions or select a rule revision using `export -revision`.

Scoring rule revisions must be 1–256 UTF-8 bytes, with no surrounding whitespace, control characters or `://`. An invalid `-revision` on `score` or `export` exits with code `2` before the database opens.

### Scores, evidence and provenance

`exact` compares the whole answer, including case and whitespace. `casefold` uses Go's Unicode simple case folding; `contains` checks a literal substring; `nonempty` ignores the reference and checks for non-whitespace text. `tool_sequence` compares all requested tool names, in order, against a JSON array encoded as a string. It measures requested calls, including `submit`; use a custom scorer to check arguments or successful execution. See [example keys](../examples/dialogue/keys.jsonl).

`score` reports counts of expected decisions, graded decisions, scorer failures or incomplete trajectories (`ungraded`), and missing decisions. An all-zero set of numeric grades still has complete coverage. Change the scoring revision to correct an ungraded decision. Each callback gets a detached copy of the evidence. Trusted Go callbacks can perform I/O; the built-in scorers run offline.

- `export -plan plan.json -db trialset.db -out history` writes the entire private history of grades for these responses. With only `-revision`, different key revisions can still coexist and a nonexistent revision gives an empty grades file.
- `export -plan plan.json -db trialset.db -out selected -keys keys.jsonl -revision v1` checks for a complete graded decision matching each key and rule. It writes the selected grades and `summary.json`, grouped by profile and scorer. Each case contributes its mean over repeats. Standard error uses the sample standard deviation of case means divided by the square root of the case count, and is null below two cases. No metric is combined across scorers.
- `view -dir selected -out results.html` generates an offline browser report. Choose a fresh file in an existing directory. The combined input limit is 256 MiB. Reports include private transcripts and audit data. Use a current browser with JavaScript enabled.

`plan.json` records the frozen case × profile × repeat matrix. `evidence.jsonl` records one row per job, with the latest attempt and committed intermediate turns. `grades.jsonl` joins by `response_id`. For SQLite, `attempts.jsonl` retains all attempts including rejected calls, quota weights (`tokens`), measured counters (`actual_tokens`), individual costs and later resolutions. `metadata.json` records the manifest, run options, executable and Go build information when available, scoring events, key digests and shared jobs across revisions. `selection` specifies the keys used for strict export. Keep the original keys, binaries and source data separately. Digests are identifiers, not signatures or secret storage.

## Configure Chat Completions

Only use an endpoint that implements non-streaming Chat Completions with `max_completion_tokens`, one choice and the configured usage and billing semantics. Verify native function calling before enabling tools. The adapter uses the pinned OpenAI Go SDK. It disables SDK retries and redirect following. A provider, gateway or network can still leave billing uncertain. No client can guarantee exactly one remote charge.

1. Obtain the confirmed HTTPS base URL, including the API path (for example `/v1/`). Keep credentials out of the URL. Run `trialset endpoint -url https://api.example.invalid/v1/` with your own base URL to get its digest. The plan stores the digest; the URL is needed again for `run`.
2. Replace the offline profile with a paid profile. The values below illustrate the units only. Replace the digest, IDs, prices, bounds and quotas with verified values. Use `served_model` when the provider returns a specific snapshot ID in place of the requested alias. Omit `temperature` to leave it unspecified. A numeric zero is sent explicitly.

```json
{
  "id": "primary", "revision": "v1", "protocol": "openai-chat/v1",
  "endpoint_hash": "REPLACE_WITH_ENDPOINT_DIGEST",
  "model": "example-model", "served_model": "example-model-snapshot",
  "max_output": 256, "temperature": 0,
  "account": "team", "currency": "USD", "cap": 1000000000,
  "limit_mode": "usage", "token_limit": 100000,
  "input_bound": 2048, "input_price": 1000, "output_price": 4000, "fee": 0,
  "pool": "shared", "concurrency": 1, "rpm": 20, "tpm": 50000
}
```

3. Plan and inspect the jobs. Set `TRIALSET_PRIMARY_BASE_URL` and `TRIALSET_PRIMARY_API_KEY` in your local environment. `PRIMARY` corresponds to profile `primary`. Keep credentials out of shell history, logs and manifests. Only `run` builds the client. Begin with a small independent test experiment.
4. **First run with a new budget ledger only:** verify the path, then run `trialset run -plan plan.json -db trialset.db -allow-paid -init-db`. This creates a new database and authorizes requests immediately. It fails if the file already exists.
5. **Resume or reuse an existing ledger:** run `trialset run -plan plan.json -db trialset.db -allow-paid`. Check the path if the ledger is missing. Creating a replacement loses the spending and attempt history used to enforce the cap and prevent duplicate requests.

For any plan containing Chat, including a mix of Echo and Chat, `status`, `resolve`, `score` and `export` also require an existing Trialset database. Echo-only plans create the database automatically when needed and reject `-init-db`.

Use `-workers` to limit concurrency and `-timeout` to set the deadline per request. Chat requests time out after one minute even if you set a longer deadline. The Chat adapter limits each response body to 16 MiB after decompression. `-max-wait` applies to each idle wait for quota or cooldown. If the next wait exceeds this limit and no requests are active, `run` returns immediately.

### Money and quotas

`plan` estimates one attempt per allowed model turn. The `cost` and `tokens` totals are decimal strings. `within_cap` compares the estimated cost with the full account cap. These estimates ignore prior work, early stops, existing charges, holds and retries.

**Usage-based limits.** Set `limit_mode` to `usage` on every profile sharing an account. Trialset checks the cost already settled and actual tokens recorded before each call, including retries and later turns. `cap` is cumulative across the database. Optional `token_limit` is cumulative too; zero means unlimited. At either threshold no further calls start. **A single call and other requests already in flight can exceed either threshold.** Start with one worker and enforce a provider-side spending limit. Positive input and output prices and conservative bounds are still required to track uncertain charges and rolling quotas. An answer with absent, incomplete or all-zero Chat usage retains its hold. Unsettled charges stop further usage-mode starts on that account until resolved.

For compatibility, omitted `limit_mode` and `reserve` enforce pre-dispatch cost reservations against `cap`. Both modes track holds, settle from reported usage and support a cumulative token limit. The account policy is fixed on registration. Do not open a fresh ledger to change policy on an active budget.

Each amount is an integer in **billionths of one currency unit**. For example, USD 1 per million input tokens means `input_price: 1000`. Round prices up. The sample reserves `2048 × 1000 + 256 × 4000 + 0 = 3072000` per attempt, or USD 0.003072. `cap` applies across the account's stored jobs, including earlier experiments. Keep an independent provider-side spending limit.

**You supply the upper bounds.** `input_bound` must cover the longest request, role framing and provider overhead. Include billable reasoning in the output bound. Verify that `max_output` actually limits all billable output. `fee` is a fixed charge per successful generation. The engine estimates charges from reported token counters at your configured prices. It cannot discover dynamic pricing, other clients' spending or a provider's true invoice. Avoid protocols whose costs you cannot bound. Underestimates can exceed the cap before a reply is received.

Use one `pool` ID for all profiles sharing a quota. Set its maximum simultaneous requests (`concurrency`), starts per rolling minute (`rpm`) and reserved tokens per rolling minute (`tpm`). Every attempt consumes quota. Keep policies fixed in a database. The worker limit applies to the entire run.

## Recovery

`status` reports missing jobs separately from unsettled attempts. Each entry in `missing` and `unsettled` includes the current job `state`. After resolution, a job authorized for retry becomes `pending`; a blocked job settled without retry stays `blocked`. Both can retain the same `reason` from the original attempt.

`run` resumes eligible work using the same plan and database. A completed response stays immutable even when its usage still needs reconciliation. A refusal, filter, length stop or wrong answer cannot trigger a replacement. Each model turn allows three attempts including the first. Attempt numbers increase throughout the job. Only confirmed rate rejections receive automatic retries. Ambiguous 429s can delay the entire pool without authorizing replay. Two consecutive unknown results impose at least a one-minute cooldown. Definitive rejections, including authentication and billing failures, pause work and settle the attempt at zero cost. `resolve` cannot reopen those jobs. A timeout, interruption, malformed response or unexpected model requires investigation. A crash can leave a reservation even when the request never reached the provider.

**Existing ledgers:** close the previous executable and back up the database and sidecars first. Opening a supported schema v2 ledger migrates it to v3, including when opened by `status`. Earlier binaries cannot reopen v3. Historical all-zero Chat charges can return to `unsettled` for review. Historical builds cannot be inferred from old data. Incompatible or changed schema definitions are rejected.

Use `resolve` only for outstanding reservations listed under `unsettled` by `status`. Check the provider's request history and billing record first. **Settling without `-retry` closes the attempt permanently.** A settled intermediate answer advances to the next turn, without repeating the original generation. Supply `-tokens N` for independently confirmed usage when the token count is missing and required by a token limit. For example, to record a known charge in billionths without authorizing another attempt:

```sh
trialset resolve -plan plan.json -db trialset.db -job JOB_ID -attempt 1 -cost 375000 -reason "usage reconciled" -evidence "statement line 17"
```

For a blocked job with attempts remaining, authorize a later retry only if the provider confirms that **no generation happened**. Supply the confirmed cost (including an explicit `-cost 0` when applicable) and include `-no-generation -retry` in the same decision. Completed jobs allow cost reconciliation only. Resolution itself sends nothing. Without sufficient evidence, keep the gap and reservation. Keep supporting references short; never put secrets into the audit trail.

Once the cause of a pause is fixed and all outstanding attempts are reconciled, `trialset resume -plan plan.json -db trialset.db -account team -profile primary -reason "endpoint verified"` records an audited unpause of that profile. Omit `-profile` to clear an account pause. This command cannot increase a cap, authorize replay, clear a cooldown or send requests. Use `run` to continue pending work.

Exit codes: `0` success, `1` operational error, `2` usage/configuration error, `3` missing or stopped answers (`run`) or incomplete grades (`score`). Check `unsettled` separately: charges can remain unsettled whether `run` exits with `0` or `3`.
