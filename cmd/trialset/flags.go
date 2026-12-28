package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/shanthropic/trialset"
)

const usage = `Usage: trialset <command> [flags]

  plan      Freeze config and cases in a new plan file
  endpoint  Compute an endpoint hash locally
  run       Collect pending responses
  status    Show coverage, outstanding charges and balances
  resolve   Record a billing decision for one attempt
  resume    Record a reason and unpause an account or profile
  score     Grade saved responses with one or more scorers per case
  export    Write a private snapshot to a new directory
  view      Write a private HTML report from an export offline

Use 'trialset <command> -h' for flags. Only run can contact a provider.
Results are JSON. Exit codes: 0 success, 1 runtime error, 2 invalid input,
3 incomplete run or score. Keep plans, databases, exports and reports private.
`

type options struct {
	command, config, cases, out, url, plan, db, keys, revision string
	dir, account, profile                                      string

	workers           int
	timeout, maxWait  time.Duration
	allowPaid, initDB bool

	job, reason, evidence string
	attempt               int
	cost                  int64
	tokens                *int64
	noGeneration, retry   bool
}

func (o *options) parse(args []string, help io.Writer) error {
	if len(args) == 0 {
		return errors.New("missing command\n" + strings.TrimSpace(usage))
	}
	if args[0] == "help" && len(args) == 2 {
		args = []string{args[1], "-h"}
	}
	o.command = args[0]
	fs := flag.NewFlagSet(o.command, flag.ContinueOnError)
	// The standard parser may include raw argument values in its diagnostics.
	fs.SetOutput(io.Discard)
	var required []string
	require := func(dst *string, name, description string) {
		fs.StringVar(dst, name, "", description+" (required)")
		required = append(required, name)
	}
	var workers, attempt, cost, tokens string
	switch o.command {
	case "-h", "-help", "--help", "help":
		fmt.Fprint(help, usage)
		return flag.ErrHelp
	case "plan":
		require(&o.config, "config", "profile configuration JSON; limit_mode: reserve (default) or usage")
		require(&o.cases, "cases", "rendered cases JSONL")
		require(&o.out, "out", "new plan JSON file; never overwritten")
	case "endpoint":
		require(&o.url, "url", "HTTPS base URL without credentials, query or fragment")
	case "view":
		require(&o.dir, "dir", "export directory")
		require(&o.out, "out", "new private HTML report file")
	case "resume":
		require(&o.plan, "plan", "frozen plan JSON already registered in this ledger")
		require(&o.db, "db", "existing local SQLite ledger")
		require(&o.account, "account", "account in this plan")
		fs.StringVar(&o.profile, "profile", "", "profile ID under this account to unpause (default: unpause the account)")
		require(&o.reason, "reason", "audit reason for unpausing, without secrets")
	case "run", "status", "resolve", "score", "export":
		require(&o.plan, "plan", "frozen plan JSON")
		require(&o.db, "db", "local SQLite file; chat requires an existing ledger except on first run with -init-db")
	default:
		return errors.New("unknown command; see 'trialset -h'")
	}
	switch o.command {
	case "run":
		fs.StringVar(&workers, "workers", "1", "maximum concurrent requests (`N` must be positive)")
		fs.DurationVar(&o.timeout, "timeout", time.Minute, "deadline per request; chat also enforces a one-minute limit")
		fs.DurationVar(&o.maxWait, "max-wait", 30*time.Second, "maximum single wait for quota or cooldown")
		fs.BoolVar(&o.allowPaid, "allow-paid", false, "authorize chat requests that may incur charges")
		fs.BoolVar(&o.initDB, "init-db", false, "create a new ledger for the first chat run only (requires -allow-paid)")
	case "resolve":
		require(&o.job, "job", "job ID from status")
		require(&attempt, "attempt", "positive decimal attempt number from status")
		require(&cost, "cost", "settled cost in integer billionths of the account currency, including zero")
		fs.StringVar(&tokens, "tokens", "", "settled token count for usage reconciliation, including zero")
		require(&o.reason, "reason", "reason for the decision")
		require(&o.evidence, "evidence", "provider evidence reference without secrets")
		fs.BoolVar(&o.noGeneration, "no-generation", false, "confirm the provider generated no response")
		fs.BoolVar(&o.retry, "retry", false, "authorize a future retry; requires -no-generation")
	case "score":
		require(&o.keys, "keys", "answer keys JSONL, one row per case/scorer pair: exact, casefold, contains, nonempty, tool_sequence")
		require(&o.revision, "revision", "scoring rule revision")
	case "export":
		require(&o.out, "out", "new directory for plan.json, evidence.jsonl and grades.jsonl")
		fs.StringVar(&o.keys, "keys", "", "require complete grades for these JSONL keys and -revision; omit for historical export")
		fs.StringVar(&o.revision, "revision", "", "select a scoring rule revision (default all)")
	}
	if err := parseFlags(fs, args[1:]); err != nil {
		if err == flag.ErrHelp {
			fmt.Fprintf(help, "Usage: trialset %s [flags]\n", o.command)
			fs.SetOutput(help)
			fs.PrintDefaults()
			switch o.command {
			case "run":
				fmt.Fprintln(help, "Chat requires -allow-paid, TRIALSET_<ID>_BASE_URL and TRIALSET_<ID>_API_KEY.\nUppercase the profile ID and replace dots and hyphens with underscores.")
				fmt.Fprintln(help, "Cases can use the declared built-in tools: add, word_count, reverse, submit.")
			case "resume":
				fmt.Fprintln(help, "This changes the pause in the shared ledger. Use run separately to collect pending responses.")
			case "score":
				fmt.Fprintln(help, "Each job counts once per applicable key. Missing responses and ungraded decisions are counted separately.")
			}
		}
		return err
	}
	for _, name := range required {
		if fs.Lookup(name).Value.String() == "" {
			return fmt.Errorf("-%s is required; see 'trialset %s -h'", name, o.command)
		}
	}
	switch o.command {
	case "run":
		if o.initDB && !o.allowPaid {
			return errors.New("-init-db requires -allow-paid")
		}
		n, err := strconv.ParseUint(workers, 10, strconv.IntSize-1)
		if err != nil || n == 0 {
			return errors.New("-workers must be a positive decimal integer")
		}
		o.workers = int(n)
		if o.timeout <= 0 || o.maxWait <= 0 {
			return errors.New("-timeout and -max-wait must be positive durations")
		}
	case "score", "export":
		if o.keys != "" && o.revision == "" {
			return errors.New("-keys requires -revision")
		}
		if o.revision != "" && !trialset.ValidRevision(o.revision) {
			return errors.New("invalid scoring -revision")
		}
	case "resolve":
		n, err := strconv.ParseUint(attempt, 10, strconv.IntSize-1)
		if err != nil || n == 0 {
			return errors.New("-attempt must be a positive decimal integer")
		}
		o.attempt = int(n)
		if o.attempt > trialset.MaxTurns*trialset.MaxAttempts {
			return fmt.Errorf("-attempt exceeds the limit of %d attempts", trialset.MaxTurns*trialset.MaxAttempts)
		}
		amount, err := strconv.ParseUint(cost, 10, 63)
		if err != nil {
			return errors.New("-cost must be a nonnegative decimal integer")
		}
		o.cost = int64(amount)
		if tokens != "" {
			count, err := strconv.ParseUint(tokens, 10, 63)
			if err != nil {
				return errors.New("-tokens must be a nonnegative decimal integer")
			}
			o.tokens = new(int64(count))
		}
		if o.retry && !o.noGeneration {
			return errors.New("-retry requires -no-generation")
		}
	}
	return nil
}

// Refuse last-value-wins overrides and missing values that would consume the
// next flag. Use -name=-value for a literal value beginning with a dash.
func parseFlags(fs *flag.FlagSet, args []string) error {
	seen := make(map[string]bool)
	for len(args) > 0 {
		arg := args[0]
		option, ok := strings.CutPrefix(arg, "-")
		if !ok {
			return errors.New("unexpected positional argument; use named flags")
		}
		name, value, inline := strings.Cut(strings.TrimPrefix(option, "-"), "=")
		if name == "h" || name == "help" {
			return flag.ErrHelp
		}
		f := fs.Lookup(name)
		if f == nil {
			return fmt.Errorf("unknown flag; see 'trialset %s -h'", fs.Name())
		}
		if seen[name] {
			return fmt.Errorf("-%s specified more than once", name)
		}
		seen[name] = true
		n := 1
		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
			if inline && value != "true" && value != "false" {
				return fmt.Errorf("-%s accepts true or false", name)
			}
		} else if !inline {
			if len(args) < 2 || strings.HasPrefix(args[1], "-") {
				return fmt.Errorf("-%s requires a value", name)
			}
			value, n = args[1], 2
		}
		if (inline || n == 2) && strings.TrimSpace(value) == "" {
			return fmt.Errorf("-%s requires a nonempty value", name)
		}
		if err := fs.Parse(args[:n]); err != nil {
			return fmt.Errorf("invalid value for -%s; see 'trialset %s -h'", name, fs.Name())
		}
		args = args[n:]
	}
	return nil
}
