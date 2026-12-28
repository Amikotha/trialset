package trialset

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"reflect"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"
)

// Audit accompanies the evidence and grades from one snapshot. SharedJobs maps
// other manifest IDs to their overlap with this plan, in this plan's order.
// Attempts are published separately so metadata.json contains no transcripts.
type Audit struct {
	Schema      string              `json:"schema"`
	ManifestID  string              `json:"manifest_id"`
	Selection   *Selection          `json:"selection,omitzero"`
	Events      []Provenance        `json:"events"`
	Resumptions []Resumption        `json:"resumptions,omitempty"`
	SharedJobs  map[string][]string `json:"shared_jobs,omitempty"`
	Attempts    []Attempt           `json:"-"`
}

// Selection identifies the scoring revision and keys selected for an export.
type Selection struct {
	Revision string                   `json:"revision"`
	Keys     map[string][]KeyIdentity `json:"keys"`
}

// Resumption records an operator unpausing an account or one of its profiles.
// The operator's audit reason must be free of secrets.
type Resumption struct {
	Account  string    `json:"account"`
	Profile  string    `json:"profile,omitempty"`
	Recorded time.Time `json:"recorded"`
	Reason   string    `json:"reason"`
}

// Attempt preserves the charge at finish. A subsequent operator decision and
// its cost are kept separately; Evidence reports the reconciled cost.
type Attempt struct {
	Schema       string      `json:"schema"`
	JobID        string      `json:"job_id"`
	Attempt      int         `json:"attempt"`
	Pool         string      `json:"pool"`
	Tokens       int64       `json:"tokens"`        // Weight charged to the rolling quota.
	ActualTokens *int64      `json:"actual_tokens"` // Measured usage at finish, nil if unknown.
	Reserved     int64       `json:"reserved"`
	Started      time.Time   `json:"started"`
	Ended        time.Time   `json:"ended,omitzero"`
	Staged       *Outcome    `json:"staged,omitzero"`
	Outcome      *Outcome    `json:"outcome,omitzero"`
	RetryNS      int64       `json:"retry_ns,omitzero"`
	ResponseID   string      `json:"response_id,omitempty"`
	Cost         *int64      `json:"cost"`
	LegacyCost   *int64      `json:"legacy_cost,omitzero"` // Original v2 charge when migration reopened the hold.
	Resolved     time.Time   `json:"resolved,omitzero"`
	Resolution   *Resolution `json:"resolution,omitzero"`
}

// Provenance describes a run invocation or a successfully saved scoring batch.
type Provenance struct {
	Kind            string                      `json:"kind"`
	Recorded        time.Time                   `json:"recorded"`
	ManifestID      string                      `json:"manifest_id"`
	Experiment      string                      `json:"experiment"`
	Revision        string                      `json:"revision"`
	Build           BuildInfo                   `json:"build"`
	Options         *DispatchOptions            `json:"options,omitzero"`
	Protocols       map[string]ProtocolIdentity `json:"protocols,omitempty"`
	ScoringRevision string                      `json:"scoring_revision,omitempty"`
	Scorers         map[string]string           `json:"scorers,omitempty"`
	Keys            map[string][]KeyIdentity    `json:"keys,omitempty"`
}

// DispatchOptions contains only the effective, non-secret run settings.
type DispatchOptions struct {
	Workers int    `json:"workers"`
	Timeout string `json:"timeout"`
	MaxWait string `json:"max_wait"`
}

// ProtocolIdentity identifies a profile's adapter and pinned revision.
type ProtocolIdentity struct {
	Protocol string `json:"protocol"`
	Revision string `json:"revision"`
}

// KeyIdentity links the private scoring input to grades without the reference.
type KeyIdentity struct {
	Scorer      string `json:"scorer"`
	KeyRevision string `json:"key_revision"`
	KeyDigest   string `json:"key_digest"`
}

// BuildInfo contains an allowlist of fields from the executing Go binary.
type BuildInfo struct {
	ExecutableDigest string            `json:"executable_digest,omitempty"`
	GoVersion        string            `json:"go_version"`
	GOOS             string            `json:"goos"`
	GOARCH           string            `json:"goarch"`
	Main             ModuleInfo        `json:"main,omitzero"`
	Dependencies     []ModuleInfo      `json:"dependencies"`
	VCS              map[string]string `json:"vcs,omitempty"`
}

// ModuleInfo records available checksums, including versioned replacements.
type ModuleInfo struct {
	Path    string      `json:"path"`
	Version string      `json:"version,omitempty"`
	Sum     string      `json:"sum,omitempty"`
	Replace *ModuleInfo `json:"replace,omitzero"`
}

const trialsetModule = "github.com/shanthropic/trialset"

func opaqueName(name string) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(name)))
}

func moduleInfo(m debug.Module, embedded bool) ModuleInfo {
	info := ModuleInfo{Path: m.Path, Version: m.Version, Sum: m.Sum}
	// Only name Trialset itself and checksummed dependencies of its own build.
	// A local module's declared import path may also identify its owner.
	if (embedded || m.Sum == "") && m.Path != trialsetModule && m.Path != "" {
		info.Path = opaqueName(m.Path)
	}
	if r := m.Replace; r != nil {
		// Local replacements can contain absolute paths and user names.
		if r.Version == "" || r.Version == "(devel)" {
			info.Replace = &ModuleInfo{Path: "local"}
		} else {
			replacement := moduleInfo(*r, embedded)
			info.Replace = &replacement
		}
	}
	return info
}

// Some hosts don't expose a readable executable. Never publish the path or
// filesystem errors, and stream the binary at most once per process.
var executableDigest = sync.OnceValue(func() string {
	path, err := os.Executable()
	if err != nil {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return fmt.Sprintf("%x", h.Sum(nil))
})

func currentBuild() BuildInfo {
	b := BuildInfo{ExecutableDigest: executableDigest(), GoVersion: runtime.Version(), GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return b
	}
	// An embedding application's import path and function names may be private.
	embedded := info.Main.Path != trialsetModule
	b.Main = moduleInfo(info.Main, embedded)
	for _, d := range info.Deps {
		b.Dependencies = append(b.Dependencies, moduleInfo(*d, embedded))
	}
	b.VCS = make(map[string]string)
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs", "vcs.revision", "vcs.time", "vcs.modified":
			b.VCS[setting.Key] = setting.Value
		}
	}
	return b
}

type provenanceRecorder interface {
	RecordProvenance(context.Context, Provenance) error
}

func newProvenance(m Manifest, kind string) Provenance {
	return Provenance{
		Kind: kind, Recorded: time.Now().UTC(), ManifestID: m.ID,
		Experiment: m.Config.Experiment, Revision: m.Config.Revision, Build: currentBuild(),
	}
}

// Run passes the options after applying its defaults and worker bound.
func recordRun(ctx context.Context, s Store, m Manifest, opts RunOptions) error {
	r, ok := s.(provenanceRecorder)
	if !ok {
		return nil
	}
	e := newProvenance(m, "run")
	e.Options = &DispatchOptions{Workers: opts.Workers, Timeout: opts.Timeout.String(), MaxWait: opts.MaxWait.String()}
	e.Protocols = make(map[string]ProtocolIdentity, len(m.Config.Profiles))
	for _, p := range m.Config.Profiles {
		e.Protocols[p.ID] = ProtocolIdentity{Protocol: p.Protocol, Revision: p.Revision}
	}
	return r.RecordProvenance(ctx, e)
}

// Stores can opt into saving a grading batch and its provenance atomically.
type scoringRecorder interface {
	SaveGradesWithProvenance(context.Context, []Grade, Provenance) error
}

func saveScoring(ctx context.Context, s Store, m Manifest, revision string, rules map[string][]scoringRule, grades []Grade) error {
	r, ok := s.(scoringRecorder)
	if !ok {
		return s.SaveGrades(ctx, grades)
	}
	// The caller's keys and scorer map may have changed during a callback.
	// Use only the exact rule values that produced the grades.
	e := newProvenance(m, "score")
	e.ScoringRevision = revision
	e.Keys = make(map[string][]KeyIdentity, len(rules))
	e.Scorers = make(map[string]string)
	for id, group := range rules {
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, rule := range group {
			e.Keys[id] = append(e.Keys[id], KeyIdentity{Scorer: rule.scorer, KeyRevision: rule.revision, KeyDigest: rule.digest})
			if _, seen := e.Scorers[rule.scorer]; seen {
				continue
			}
			name := runtime.FuncForPC(reflect.ValueOf(rule.fn).Pointer()).Name()
			if !strings.HasPrefix(name, trialsetModule+"/score.") {
				name = opaqueName(name)
			}
			e.Scorers[rule.scorer] = name
		}
	}
	return r.SaveGradesWithProvenance(ctx, grades, e)
}

func writeAudit(ctx context.Context, audit Audit, stage string) error {
	if err := writeExport(ctx, stage, "metadata.json", []Audit{audit}); err != nil {
		return err
	}
	return writeExport(ctx, stage, "attempts.jsonl", audit.Attempts)
}
