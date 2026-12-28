// Run an offline evaluation and compare two versions of a scoring rule:
// go run ./examples/custom
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/shanthropic/trialset"
	"github.com/shanthropic/trialset/provider/echo"
	"github.com/shanthropic/trialset/score"
	"github.com/shanthropic/trialset/store/sqlite"
)

func main() {
	if err := example(context.Background()); err != nil {
		log.Fatal(err)
	}
}

func example(ctx context.Context) error {
	dir, err := os.MkdirTemp("", "trialset-example-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	model := trialset.Profile{
		ID: "local", Revision: "v1", Protocol: trialset.Echo, Model: "echo", MaxOutput: 32,
		Account: "offline", Currency: "USD", InputBound: 128, Pool: "local", Concurrency: 1, RPM: 60, TPM: 10000,
	}
	m, err := trialset.Plan(trialset.Config{
		Schema: trialset.Schema, Experiment: "postcards", Revision: "v1", Repeats: 1, Profiles: []trialset.Profile{model},
	}, []trialset.Case{{ID: "city", Messages: []trialset.Message{{Role: "user", Content: "zürich"}}}})
	if err != nil {
		return err
	}
	db, err := sqlite.Open(filepath.Join(dir, "answers.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	providers := map[string]trialset.Provider{model.ID: echo.Provider{}}
	report, err := trialset.Run(ctx, db, m, providers, trialset.RunOptions{})
	if err != nil {
		return err
	}
	if report.Completed != report.Total {
		return fmt.Errorf("missing: %v", report.Missing)
	}

	reference := "Zürich"
	keys := []trialset.Key{{CaseID: "city", Revision: "v1", Scorer: "city", Reference: &reference}}
	for i, rule := range []trialset.Scorer{score.Exact, caseInsensitive} {
		revision := fmt.Sprintf("v%d", i+1)
		grades, err := trialset.Score(ctx, db, m, keys, revision, map[string]trialset.Scorer{"city": rule})
		if err != nil {
			return err
		}
		if len(grades) != 1 || grades[0].Score == nil {
			return fmt.Errorf("no grade for %s", revision)
		}
		fmt.Printf("%s: %.0f\n", revision, *grades[0].Score)
	}
	return nil
}

func caseInsensitive(_ context.Context, e trialset.Evidence, reference string) (trialset.Result, error) {
	result := trialset.Result{Reason: "different"}
	if strings.EqualFold(e.Outcome.Text, reference) {
		result = trialset.Result{Score: 1, Reason: "equal_fold"}
	}
	return result, nil
}
