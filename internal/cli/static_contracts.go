package cli

import (
	"context"
	"slices"
	"strings"

	"github.com/jinyongp/devtools/internal/protocol"
)

const portPattern = `^([1-9][0-9]{0,3}|[1-5][0-9]{4}|6[0-4][0-9]{3}|65[0-4][0-9]{2}|655[0-2][0-9]|6553[0-5])$`

func presentInput(name string) map[string]any { return map[string]any{"required": []string{name}} }

// inputConditions returns the conditions every input must meet, including the
// published form of the static rules.
func (c *Command) inputConditions() []map[string]any {
	conditions := slices.Clone(c.InputAllOf)
	for _, rule := range c.StaticRules {
		conditions = append(conditions, rule.schema())
	}
	return conditions
}

func staticContract(c *Command) {
	c.StaticRules = optionRules(c)
	for i := range c.Options {
		o := &c.Options[i]
		if (o.Name == "file" || strings.HasSuffix(o.Name, "-file")) && o.MinLength == 0 {
			o.MinLength = 1
		}
		if c.Name == "doctor" && o.Name == "timeout" {
			o.Pattern = `^\+?(([0-9]+(\.[0-9]*)?|\.[0-9]+)(ns|us|µs|μs|ms|s|m|h))+$`
		}
		if c.Name == "proxy start" && o.Name == "port" || c.Name == "expose start" && o.Name == "serve-port" {
			o.Pattern = portPattern
		}
	}
	if c.Name == "proxy add" {
		c.Arguments[1].Pattern = portPattern
	}
	run := c.Run
	c.Run = func(ctx context.Context, streams IO, r Request) (any, *protocol.Error) {
		for _, rule := range c.StaticRules {
			if e := rule.failure(r); e != nil {
				return nil, e
			}
		}
		return run(ctx, streams, r)
	}
}
