package cli

import (
	"flag"
	"fmt"
	"io"
	"slices"
)

// sandbox commit (api.md §3): request a commit, then long-poll
// wait_for=committed until commit_pending is false.
func runSandbox(c *client, args []string, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "commit" {
		return fmt.Errorf("usage: orrery sandbox commit <id>")
	}
	fs := flag.NewFlagSet("sandbox commit", flag.ContinueOnError)
	fs.SetOutput(stderr)
	idem := fs.String("idempotency-key", "", "idempotency key")
	if err := fs.Parse(args[1:]); err != nil {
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
