# Changelog

## [v0.1.0](https://github.com/Amikotha/trialset/releases/tag/v0.1.0) · 2026-12-28

First public release of the Go library and `trialset` CLI.

- Plan and run single prompts, scripted conversations and tool-using agents with Echo or OpenAI-compatible Chat Completions.
- Save attempts, usage, tool results and final responses in SQLite. Resume incomplete runs and reconcile uncertain charges.
- Apply multiple scoring rules to saved responses and retain the history of key and rule revisions.
- Export JSON Lines, per-scorer statistics and an offline HTML report with transcripts and build metadata.

**Development databases:** Back up any schema v2 database before opening it. Trialset migrates it to v3 on first use. Review `unsettled` for earlier Chat responses with all-zero usage. See [recovery](docs/operations.md#recovery).
