package cli

import (
	"flag"
	"fmt"
	"io"
	"text/tabwriter"
)

func runVolume(c *client, args []string, stderr io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: orrery volume create|ls|rm|push|pull")
	}
	switch args[0] {
	case "create":
		fs := flag.NewFlagSet("volume create", flag.ContinueOnError)
		fs.SetOutput(stderr)
		mode := fs.String("mode", "", `"rw" (default) or "ro"`)
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return fmt.Errorf("usage: orrery volume create [--mode rw|ro] <name>")
		}
		volume, err := c.CreateVolumeMode(ctx, fs.Arg(0), *mode, "")
		if err != nil {
			return err
		}
		return c.print(volume)
	case "ls":
		fs := flag.NewFlagSet("volume ls", flag.ContinueOnError)
		fs.SetOutput(stderr)
		limit := fs.Int("limit", 0, "page size (1-200)")
		cursor := fs.String("cursor", "", "page cursor")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return fmt.Errorf("usage: orrery volume ls")
		}
		return listVolumes(c, *limit, *cursor)
	case "rm":
		if len(args) != 3 {
			return fmt.Errorf("usage: orrery volume rm <volume> <path>")
		}
		commit, err := c.DeleteVolumePath(ctx, args[1], args[2])
		if err != nil {
			return err
		}
		return c.print(commit)
	case "push":
		if len(args) != 3 {
			return fmt.Errorf("usage: orrery volume push <dir> <volume>[:<path>]")
		}
		commit, err := c.PushVolume(ctx, args[1], args[2])
		if err != nil {
			return err
		}
		return c.print(commit)
	case "pull":
		if len(args) != 3 {
			return fmt.Errorf("usage: orrery volume pull <volume>[:<path>] <dir>")
		}
		return c.PullVolume(ctx, args[1], args[2])
	default:
		return fmt.Errorf("unknown volume command %q", args[0])
	}
}

func listVolumes(c *client, limit int, cursor string) error {
	page, err := c.ListVolumes(ctx, limit, cursor)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(c.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tMODE\tSTATE\tHELD_BY\tCOMMITTED")
	for _, item := range page.Items {
		held := "-"
		if item.HeldBy != nil {
			held = *item.HeldBy
		}
		committed := "-"
		if item.CommittedAt != nil {
			committed = item.CommittedAt.Format("2006-01-02T15:04:05Z07:00")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", item.ID, item.Name, item.Mode, item.State, held, committed)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if page.NextCursor != nil {
		fmt.Fprintln(c.out, "next_cursor:", *page.NextCursor)
	}
	return nil
}
