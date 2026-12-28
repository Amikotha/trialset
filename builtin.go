package trialset

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// BuiltinTools returns a fresh registry of deterministic offline tools. Each
// call accepts at most 16 KiB of JSON and returns plain text.
func BuiltinTools() map[string]Tool {
	return map[string]Tool{
		"add": {
			Spec: ToolSpec{
				Name: "add", Revision: "v1",
				Description: "Add two signed 64-bit integers.",
				Parameters:  `{"type":"object","properties":{"x":{"type":"integer"},"y":{"type":"integer"}},"required":["x","y"],"additionalProperties":false}`,
			},
			Call: builtinAdd,
		},
		"word_count": stringTool("word_count", "text", "Count words separated by Unicode whitespace.", func(s string) string {
			return strconv.Itoa(len(strings.Fields(s)))
		}),
		"reverse": stringTool("reverse", "text", "Reverse Unicode code points.", func(s string) string {
			r := []rune(s)
			slices.Reverse(r)
			return string(r)
		}),
		"submit": stringTool("submit", "answer", "Submit the final answer.", func(s string) string {
			return s
		}),
	}
}

func builtinArgs(ctx context.Context, raw string, dst any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return readDocument(strings.NewReader(raw), 16<<10, dst)
}

func builtinAdd(ctx context.Context, raw string) (string, error) {
	var args struct {
		X *int64 `json:"x"`
		Y *int64 `json:"y"`
	}
	if err := builtinArgs(ctx, raw, &args); err != nil {
		return "", err
	}
	if args.X == nil || args.Y == nil {
		return "", errors.New("add requires x and y")
	}
	x, y := *args.X, *args.Y
	if (y > 0 && x > math.MaxInt64-y) || (y < 0 && x < math.MinInt64-y) {
		return "", errors.New("sum exceeds int64 range")
	}
	return strconv.FormatInt(x+y, 10), nil
}

func stringTool(name, field, description string, apply func(string) string) Tool {
	const schema = `{"type":"object","properties":{%[1]q:{"type":"string"}},"required":[%[1]q],"additionalProperties":false}`
	return Tool{
		Spec: ToolSpec{
			Name: name, Revision: "v1",
			Description: description,
			Parameters:  fmt.Sprintf(schema, field),
		},
		Call: func(ctx context.Context, raw string) (string, error) {
			var args map[string]*string
			if err := builtinArgs(ctx, raw, &args); err != nil {
				return "", err
			}
			if len(args) != 1 || args[field] == nil {
				return "", fmt.Errorf("%s requires only %s", name, field)
			}
			return apply(*args[field]), nil
		},
	}
}
