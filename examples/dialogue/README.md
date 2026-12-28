# Offline dialogue and tools

From the repository root, use fresh output paths. Echo needs no API key.

```sh
go run ./cmd/trialset plan -config examples/dialogue/config.json -cases examples/dialogue/cases.jsonl -out dialogue.json
go run ./cmd/trialset run -plan dialogue.json -db dialogue.db
go run ./cmd/trialset score -plan dialogue.json -db dialogue.db -keys examples/dialogue/keys.jsonl -revision v1
go run ./cmd/trialset export -plan dialogue.json -db dialogue.db -keys examples/dialogue/keys.jsonl -revision v1 -out dialogue-export
go run ./cmd/trialset view -dir dialogue-export -out dialogue.html
```

Open `dialogue.html` locally. Expect three completed cases and six passing grades:

- `meeting`: Echo repeats each message. Two scripted `follow_ups` move the meeting to Tuesday and confirm it. `casefold` and `contains` check the last reply.
- `sum`: Echo requests `add` for 17 and 25, then echoes the tool reply `42`.
- `words`: `word_count` returns `3` for `café au lait`. After Echo repeats `3`, the follow-up requests `reverse` on `café`. Check the final answer `éfac` and the order of the two calls.

`max_turns` counts model calls, including the call that echoes each tool reply. Echo recognizes user messages like `{"call":"add","arguments":{"x":17,"y":25}}` for declared tools.

Copy each tool spec exactly from `BuiltinTools()`; `parameters` is a JSON Schema encoded as a string. Declaring `submit` requires the agent to finish by calling it with a string `answer`. These cases allow plain text completion. In the keys, `tool_sequence` takes a JSON array of tool names encoded as a string.
