# Changelog

## Unreleased

- Added multi-turn dialogue, custom agents, native tool exchanges, explicit submissions and checkpointed transcripts.
- Added usage-based cost and token limits, per-turn retry budgets and an audited resume command. SQLite migrates v2 ledgers to v3 on open.
- Added multiple scorers per case, strict grade selection, repeat-aware summaries and an offline interactive HTML viewer.
- Recorded build and scoring provenance, attempts and resolution history. Retained the identities of existing single-turn plans.
- Changed `Message` and `Outcome` to contain slices. Go callers should use keyed literals and compare individual fields or use `reflect.DeepEqual`.

- Added deterministic single-turn plans, offline echo and OpenAI-compatible Chat Completions.
- Added bounded scheduling, SQLite reservations and recovery, and operator reconciliation.
- Added exact and custom offline scoring with versioned grades, JSON Lines exports and a local CLI.
