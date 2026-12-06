package cli

import "github.com/jinyongp/devtools/internal/cli/presentation"

func commandDisplayContext(command Command, r Request) presentation.DisplayContext {
	_, bundleExplicit := r.OptionOffsets["bundle"]
	c := presentation.DisplayContext{BundleExplicit: bundleExplicit}
	if command.Collection != nil {
		c.ContinuedPage = r.Options["cursor"] != ""
		_, sortExplicit := r.OptionOffsets["sort"]
		_, orderExplicit := r.OptionOffsets["order"]
		c.SortExplicit = sortExplicit || orderExplicit
		c.SortPaths = command.Collection.Query.Sorts
	}
	if command.Name == "bundle set" {
		c.MembersKnown, c.MemberNames = true, append([]string(nil), r.ListOptions["key"]...)
	}
	switch command.Name {
	case "cleanup maintain":
		c.Target = r.Options["profile"]
	case "variable set", "variable unset", "secret set", "secret unset", "secret generate":
		c.EnvironmentKnown, c.Environment = true, r.Options["env"]
		fallthrough
	case "env create", "env remove", "bundle set", "bundle rename", "bundle remove", "command add", "command update", "command remove", "command rename", "command env", "proxy env", "config tool add", "config tool update", "config tool remove", "config preset add", "config preset update", "config preset remove":
		if len(r.Args) > 0 {
			c.Target = r.Args[0]
		}
		if (command.Name == "command rename" || command.Name == "bundle rename") && len(r.Args) > 1 {
			c.Destination = r.Args[1]
		}
	}
	return c
}
