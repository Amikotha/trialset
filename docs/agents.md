# Evaluating conversations and agents

One job evaluates one case on one profile for one repeat. Each new model call gets a separate dispatch decision. A tool call and its reply belong to the same model turn. The complete [offline example](../examples/dialogue/) works with the CLI.

## Scripted conversations

```json
{"case_id":"rewrite","messages":[{"role":"system","content":"You edit copy."},{"role":"user","content":"Write a two-sentence invitation."}],"follow_ups":["Now make it one sentence.","Translate it to German."],"max_turns":3}
```

`messages` may include prior history. Start with an optional system instruction, alternate user and assistant messages, and end with a user prompt. These supplied messages are context and incur no separate evaluation turns. Every `follow_ups` entry is sent after a generated assistant reply, with full preceding history. The default turn count is one plus the number of follow-ups. Every model turn resends the growing context, so size input bounds for the longest request.

## Tool-using agents

Put the complete tool declarations in each case's `tools` array. In Go, use `trialset.BuiltinTools()["add"].Spec` to avoid retyping a schema. The CLI supports `add`, `word_count`, `reverse` and `submit`. A tool name alone does not authorize execution. Its name, description, JSON Schema string and revision must match the supplied registry. Set `max_turns` explicitly from 2 to 64 for tool use and custom agents.

The model chooses calls through the Chat Completions `tools` protocol. Trialset validates each call, executes the declared functions in order, attaches results by call ID and requests the next model turn. An ordinary answer ends a tool loop unless a scripted follow-up or custom controller continues it. Declare `submit` for an explicit final answer: the assistant must call it alone with `{"answer":"..."}`. A plain answer prompts the model to submit within the remaining turns. Use this mode separately from follow-ups and custom controllers.

`Outcome.Text` preserves the original assistant text. `Outcome.Answer()` returns the submission when present. Scorers can inspect `Evidence.Turns` and the final `Evidence.Outcome`. `trialset.Transcript(c, e)` rebuilds the conversation. In the offline example the JSON user prompt drives the Echo test double; a real Chat model receives normal natural-language prompts and chooses its own calls.

## Custom Go controllers

For a dynamic user simulator, choose the next message based on the actual response. Bind the controller by name and revision in the case. Set `RunOptions.Agents` before calling `Run`:

```go
c := trialset.Case{
    ID: "clarify", Agent: "customer", AgentRevision: "v1", MaxTurns: 2,
    Messages: []trialset.Message{{Role: "user", Content: "Book a table."}},
}
opts := trialset.RunOptions{Agents: map[string]trialset.Agent{
    "customer": {Revision: "v1", Next: func(ctx context.Context, s trialset.AgentState) (string, error) {
        if s.Turn == 1 && strings.Contains(s.Output.Text, "?") {
            return "Two people at seven.", nil
        }
        return "", nil // accept the last answer
    }},
}}
```

Implement `trialset.Tool{Spec: spec, Call: fn}` to add a local function. `fn` receives a context and raw JSON object string and returns `(string, error)`. Check required arguments, ranges and types inside the function. The schema tells the model how to call the tool. The runtime enforces the declaration, call shape and size; it does not implement arbitrary JSON Schema constraints. Tool errors produce a generic reply, allowing the model to correct its arguments. Outputs are limited to 64 KiB. Built-in tools accept up to 16 KiB of arguments.

**Callbacks run in the application process with its privileges.** Use trusted, deterministic, concurrent-safe functions that honor context cancellation. Keep credentials out of results, avoid external side effects and route every generation through the runner so accounting remains complete. There is no shell, code executor or sandbox in the CLI. A tool's return value is sent to the model and saved in the ledger. Bump revisions when changing behavior.

## Interruption and grading

The SQLite store checkpoints a returned candidate before tool or agent processing. While the callback runs, new starts sharing the account wait. The local processing context has a five-second deadline independent of the provider timeout. A graceful shutdown allows the current turn to finish within that window. If the process dies during local processing, the reply is retained on reopen with `processing_interrupted`; no callback or model request is replayed automatically. Once the full intermediate turn commits, a restart reuses its tool results and sends only the next eligible request. An unresolved intermediate charge must be reconciled first.

`max_turns` counts generated turns; rejected attempts do not consume a turn. The account and optional per-case `token_limit` and `cost_limit` determine whether another request may start. An exhausted or interrupted trajectory may have a recorded response but no valid final answer. Inspect `stopped` and `outcome.limit`; these responses remain ungraded and cannot pass strict export. A complete submission on the last allowed turn is valid. See [operations](operations.md) for recovery and cost semantics.
