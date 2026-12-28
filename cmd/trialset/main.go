// Command trialset plans, collects, scores and displays model and agent evaluations.
package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"

	"github.com/shanthropic/trialset"
	"github.com/shanthropic/trialset/provider/echo"
	"github.com/shanthropic/trialset/provider/openai"
	"github.com/shanthropic/trialset/score"
	"github.com/shanthropic/trialset/store/sqlite"
	"github.com/shanthropic/trialset/viewer"
)

const (
	success    = 0
	failure    = 1
	invalid    = 2
	incomplete = 3
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func cli(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	var o options
	if err := o.parse(args, stderr); err != nil {
		if err == flag.ErrHelp {
			return success
		}
		fmt.Fprintln(stderr, "trialset:", err)
		return invalid
	}
	result, code, err := o.execute(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "trialset %s: %v\n", o.command, err)
	}
	if result != nil {
		if err := writeJSON(stdout, result); err != nil {
			fmt.Fprintln(stderr, "trialset: write result:", err)
			return failure
		}
	}
	return code
}

func (o options) execute(ctx context.Context) (result any, code int, err error) {
	if err := ctx.Err(); err != nil {
		return nil, failure, err
	}
	switch o.command {
	case "endpoint":
		hash, err := openai.EndpointHash(o.url)
		if err != nil {
			return nil, invalid, errors.New("-url requires an HTTPS base URL without credentials, query or fragment")
		}
		return map[string]string{"endpoint_hash": hash}, success, nil
	case "plan":
		return o.createPlan()
	case "view":
		if err := viewer.Write(o.dir, o.out); err != nil {
			return nil, failure, err
		}
		return map[string]string{"out": o.out}, success, nil
	}
	if err := o.checkPaths(); err != nil {
		return nil, invalid, err
	}
	m, err := load(o.plan, trialset.LoadManifest)
	if err != nil {
		return nil, invalid, err
	}
	chat := slices.ContainsFunc(m.Config.Profiles, func(p trialset.Profile) bool { return p.Protocol == trialset.Chat })
	if o.initDB && !chat {
		return nil, invalid, errors.New("-init-db requires a plan with a chat profile")
	}
	var providers map[string]trialset.Provider
	var keys []trialset.Key
	switch o.command {
	case "run":
		providers, err = runProviders(m.Config.Profiles, o.allowPaid)
	case "score", "export":
		// Validate keys before opening or recovering the database.
		if o.keys != "" {
			keys, err = load(o.keys, trialset.LoadKeys)
			if err != nil {
				return nil, invalid, err
			}
			if o.command == "score" {
				err = trialset.ValidateKeys(m, keys, score.Builtins())
			} else {
				err = trialset.ValidateKeySet(m, keys)
			}
		}
	case "resume":
		if !slices.ContainsFunc(m.Config.Profiles, func(p trialset.Profile) bool {
			return p.Account == o.account && (o.profile == "" || p.ID == o.profile)
		}) {
			err = errors.New("-account and optional -profile must match a profile in this plan")
		}
	case "resolve":
		i := slices.IndexFunc(m.Jobs, func(job trialset.Job) bool { return job.ID == o.job })
		if i < 0 {
			return nil, invalid, errors.New("-job must identify a job in this plan; see trialset status")
		}
		// Attempt numbers span turns. The store checks retries within each turn.
		limit := max(1, m.Jobs[i].TurnLimit) * trialset.MaxAttempts
		if o.attempt > limit || o.retry && o.attempt == limit {
			err = fmt.Errorf("-attempt or retry exceeds this job's limit of %d attempts", limit)
		}
	}
	if err != nil {
		return nil, invalid, err
	}
	open := sqlite.Open
	if o.initDB {
		open = sqlite.Create
	} else if chat || o.command == "resume" {
		open = sqlite.OpenExisting
	}
	s, err := open(o.db)
	if err != nil {
		if o.command == "resume" {
			return nil, failure, fmt.Errorf("open existing ledger: %w; verify -db", err)
		}
		if chat && !o.initDB {
			return nil, failure, fmt.Errorf("open existing chat ledger: %w; verify -db, use run -allow-paid -init-db only for a new ledger", err)
		}
		return nil, failure, fmt.Errorf("open database: %w", err)
	}
	defer func() {
		if closeErr := s.Close(); closeErr != nil {
			code, err = failure, errors.Join(err, fmt.Errorf("close database: %w", closeErr))
		}
	}()
	switch o.command {
	case "run":
		r, err := trialset.Run(ctx, s, m, providers, trialset.RunOptions{
			Workers: o.workers, Timeout: o.timeout, MaxWait: o.maxWait,
			Tools: trialset.BuiltinTools(),
		})
		if err != nil {
			if r.Total > 0 {
				return r, failure, err
			}
			return nil, failure, err
		}
		if r.Completed != r.Total || len(r.Stopped) > 0 {
			return r, incomplete, nil
		}
		return r, success, nil
	case "resume":
		// Don't register a new plan in a potentially unrelated ledger.
		if _, err := s.Evidence(ctx, m.ID); err != nil {
			return nil, failure, fmt.Errorf("verify plan in existing ledger: %w", err)
		}
		if err := s.ResumeManifest(ctx, m.ID, o.account, o.profile, o.reason); err != nil {
			return nil, failure, err
		}
		return map[string]string{"manifest_id": m.ID, "account": o.account, "profile": o.profile}, success, nil
	case "resolve":
		err := trialset.Resolve(ctx, s, m, trialset.Resolution{
			JobID: o.job, Attempt: o.attempt, Cost: &o.cost, Tokens: o.tokens, Reason: o.reason,
			Evidence: o.evidence, NoGeneration: o.noGeneration, Retry: o.retry,
		})
		if err != nil {
			return nil, failure, err
		}
		fallthrough
	case "status":
		r, err := trialset.Status(ctx, s, m)
		if err != nil {
			return nil, failure, err
		}
		return r, success, nil
	case "score":
		grades, err := trialset.Score(ctx, s, m, keys, o.revision, score.Builtins())
		if err != nil {
			return nil, failure, err
		}
		perCase := make(map[string]int, len(m.Cases))
		for _, key := range keys {
			perCase[key.CaseID]++
		}
		total := 0
		for _, job := range m.Jobs {
			total += perCase[job.CaseID]
		}
		graded := 0
		for _, g := range grades {
			if g.Score != nil {
				graded++
			}
		}
		if graded < total {
			code = incomplete
		}
		return map[string]int{
			"total": total, "graded": graded,
			"ungraded": len(grades) - graded, "missing": total - len(grades),
		}, code, nil
	case "export":
		if o.keys != "" {
			err = trialset.ExportSelected(ctx, s, m, o.out, o.revision, keys)
		} else {
			err = trialset.Export(ctx, s, m, o.out, o.revision)
		}
		if err != nil {
			return nil, failure, err
		}
		return map[string]string{"manifest_id": m.ID, "out": o.out}, success, nil
	}
	return nil, invalid, errors.New("unknown command")
}

func load[T any](path string, decode func(io.Reader) (T, error)) (T, error) {
	f, err := os.Open(path)
	if err != nil {
		var zero T
		return zero, err
	}
	defer f.Close()
	v, err := decode(f)
	if err != nil {
		return v, fmt.Errorf("read %q: %w", path, err)
	}
	return v, nil
}

func (o options) createPlan() (any, int, error) {
	config, err := load(o.config, trialset.LoadConfig)
	if err != nil {
		return nil, invalid, err
	}
	cases, err := load(o.cases, trialset.LoadCases)
	if err != nil {
		return nil, invalid, err
	}
	m, err := trialset.Plan(config, cases)
	if err != nil {
		return nil, invalid, err
	}
	f, err := os.OpenFile(o.out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, failure, fmt.Errorf("create new plan: %w", err)
	}
	if err := errors.Join(writeJSON(f, m), f.Close()); err != nil {
		return nil, failure, errors.Join(err, os.Remove(o.out))
	}
	return map[string]any{"manifest_id": m.ID, "jobs": len(m.Jobs), "estimates": m.Estimates()}, success, nil
}

func writeJSON(w io.Writer, value any) error {
	if err := json.MarshalWrite(w, value, json.Deterministic(true)); err != nil {
		return err
	}
	_, err := io.WriteString(w, "\n")
	return err
}

func runProviders(profiles []trialset.Profile, allowPaid bool) (map[string]trialset.Provider, error) {
	providers := make(map[string]trialset.Provider, len(profiles))
	chat := make(map[string]trialset.Profile)
	replace := strings.NewReplacer("-", "_", ".", "_")
	for _, p := range profiles {
		switch p.Protocol {
		case trialset.Echo:
			providers[p.ID] = echo.Provider{}
		case trialset.Chat:
			if !allowPaid {
				return nil, errors.New("chat profiles require explicit -allow-paid; review the plan and spending caps first")
			}
			prefix := "TRIALSET_" + replace.Replace(strings.ToUpper(p.ID))
			if other, ok := chat[prefix]; ok {
				return nil, fmt.Errorf("profiles %q and %q share the environment prefix %s", other.ID, p.ID, prefix)
			}
			chat[prefix] = p
		default:
			return nil, errors.New("unsupported profile protocol")
		}
	}
	for prefix, p := range chat {
		urlName, keyName := prefix+"_BASE_URL", prefix+"_API_KEY"
		provider, err := openai.New(p, os.Getenv(urlName), os.Getenv(keyName))
		if err != nil {
			return nil, fmt.Errorf("check %s against the pinned endpoint hash and set a valid %s", urlName, keyName)
		}
		providers[p.ID] = provider
	}
	return providers, nil
}
