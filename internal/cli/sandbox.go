package cli

import (
	"flag"
	"fmt"
	"io"
	"slices"

	orreryclient "github.com/zibyn/orrery/client"
)

// runSandbox covers the commands that act on one Sandbox: commit and the
// Service Binding commands (api.md §3). Service is the recommended way to
// connect; raw Link will be removed in ticket 09.
func runSandbox(c *client, args []string, stderr io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: orrery sandbox commit|bindings|bind|unbind")
	}
	switch args[0] {
	case "commit":
		return runSandboxCommit(c, args[1:], stderr)
	case "bindings":
		fs := flag.NewFlagSet("sandbox bindings", flag.ContinueOnError)
		fs.SetOutput(stderr)
		limit := fs.Int("limit", 0, "page size (1-200)")
		cursor := fs.String("cursor", "", "page cursor")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return fmt.Errorf("usage: orrery sandbox bindings [--limit N] [--cursor C] <sandbox-id>")
		}
		page, err := c.ListSandboxBindings(ctx, fs.Arg(0), *limit, *cursor)
		if err != nil {
			return err
		}
		return c.print(page)
	case "bind", "unbind":
		fs := flag.NewFlagSet("sandbox "+args[0], flag.ContinueOnError)
		fs.SetOutput(stderr)
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 2 {
			return fmt.Errorf("usage: orrery sandbox %s <sandbox-id> <service-id>", args[0])
		}
		var (
			binding *orreryclient.SandboxBinding
			err     error
		)
		if args[0] == "bind" {
			binding, err = c.CreateSandboxBinding(ctx, fs.Arg(0), fs.Arg(1))
		} else {
			binding, err = c.DeleteSandboxBinding(ctx, fs.Arg(0), fs.Arg(1))
		}
		if err != nil {
			return err
		}
		return c.print(binding)
	default:
		return fmt.Errorf("unknown sandbox command %q", args[0])
	}
}

// sandbox commit (api.md §3): request a commit, then long-poll
// wait_for=committed until commit_pending is false.
func runSandboxCommit(c *client, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("sandbox commit", flag.ContinueOnError)
	fs.SetOutput(stderr)
	idem := fs.String("idempotency-key", "", "idempotency key")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: orrery sandbox commit [--idempotency-key KEY] <id>")
	}
	sb, err := c.CommitSandbox(ctx, fs.Arg(0), *idem)
	for err == nil && sb.CommitPending {
		sb, err = c.GetSandbox(ctx, sb.ID, "committed")
	}
	if err != nil {
		return err
	}
	if err := c.print(sb); err != nil {
		return err
	}
	// A stop or a lost Node also ends the wait; only the lost Node drops the writes.
	if sb.State == "failed" || slices.Contains(sb.Conditions, "changes_lost") {
		return fmt.Errorf("Sandbox %s ended %s %v; the commit did not complete", sb.ID, sb.State, sb.Conditions)
	}
	return nil
}
