package main

import (
	"flag"
	"io"
	"strings"
	"testing"
)

func TestFlags(t *testing.T) {
	const resolve = "resolve -plan p -db d -job j -reason ok -evidence e -attempt 1"
	for _, args := range []string{
		"run -plan p -db -allow-paid", "run -db d -plan p extra",
		"run -plan p --plan=q -db d", "run -plan p -db d --allow-paid=false -allow-paid",
		"run -plan p -db d -allow-paid=1", "run -plan p -db d -workers=0",
		"run -plan p -db d -workers=0x10", "run -plan p -db d -timeout 0s",
		"run -plan p -db d -max-wait=-1s", "status -plan p -db d -allow-paid",
		"run -plan p -db d -init-db", "status -plan p -db d -init-db",
		"export -plan p -db d -out dir -revision=", "score -plan p -db d -keys k",
		"export -plan p -db d -out dir -keys k", "view -dir dir -out out -db d",
		"resume -plan p -db d -account a", "resume -plan p -db d -account a -reason ok -allow-paid",
		resolve, resolve + " -cost 0 -retry", resolve + " -cost 9223372036854775808", resolve + " -cost 0x20",
		resolve + " -cost 0 -tokens=-1", resolve + " -cost 0 -tokens 9223372036854775808",
	} {
		var o options
		if err := o.parse(strings.Fields(args), io.Discard); err == nil || err == flag.ErrHelp {
			t.Errorf("expected usage error for %q, got %v", args, err)
		}
	}
}

func TestResolveTokens(t *testing.T) {
	const cmd = "resolve -plan p -db d -job j -reason ok -evidence e -attempt 4 -cost 0"
	for extra, want := range map[string]*int64{"": nil, " -tokens 0": new(int64(0)), " -tokens 42": new(int64(42))} {
		var o options
		if err := o.parse(strings.Fields(cmd+extra), io.Discard); err != nil {
			t.Fatal(err)
		}
		if (o.tokens == nil) != (want == nil) || want != nil && *o.tokens != *want {
			t.Errorf("unexpected token count for %q: %v", extra, o.tokens)
		}
	}
}
