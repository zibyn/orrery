package cli

import (
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"

	orreryclient "github.com/zibyn/orrery/client"
)

// service create|ls|get|rm and service endpoint add|ready|rm (api.md §3).
// A Service is the recommended way to connect a Sandbox to a dependency; raw
// Link will be removed in ticket 09.
func runService(c *client, args []string, stderr io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: orrery service create|ls|get|rm|endpoint")
	}
	switch args[0] {
	case "create":
		return runServiceCreate(c, args[1:], stderr)
	case "ls":
		fs := flag.NewFlagSet("service ls", flag.ContinueOnError)
		fs.SetOutput(stderr)
		limit := fs.Int("limit", 0, "page size (1-200)")
		cursor := fs.String("cursor", "", "page cursor")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return fmt.Errorf("usage: orrery service ls [--limit N] [--cursor C]")
		}
		page, err := c.ListServices(ctx, *limit, *cursor)
		if err != nil {
			return err
		}
		return c.print(page)
	case "get", "rm":
		fs := flag.NewFlagSet("service "+args[0], flag.ContinueOnError)
		fs.SetOutput(stderr)
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return fmt.Errorf("usage: orrery service %s <service-id>", args[0])
		}
		var (
			service *orreryclient.Service
			err     error
		)
		if args[0] == "get" {
			service, err = c.GetService(ctx, fs.Arg(0))
		} else {
			service, err = c.DeleteService(ctx, fs.Arg(0))
		}
		if err != nil {
			return err
		}
		return c.print(service)
	case "endpoint":
		return runServiceEndpoint(c, args[1:], stderr)
	default:
		return fmt.Errorf("unknown service command %q", args[0])
	}
}

func runServiceCreate(c *client, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("service create", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ports := fs.String("ports", "", "comma-separated ports, e.g. 5432,5433")
	consumers := fs.String("allowed-consumers", "", "comma-separated Sandbox ids allowed to bind")
	idem := fs.String("idempotency-key", "", "idempotency key")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 || *ports == "" {
		return fmt.Errorf("usage: orrery service create [--ports PORT[,PORT...]] [--allowed-consumers ID[,ID...]] <name>")
	}
	parsedPorts, err := parsePorts(*ports)
	if err != nil {
		return err
	}
	service, err := c.CreateService(ctx, orreryclient.CreateServiceRequest{
		Name: fs.Arg(0), Ports: parsedPorts, AllowedConsumers: splitList(*consumers),
	}, *idem)
	if err != nil {
		return err
	}
	return c.print(service)
}

func runServiceEndpoint(c *client, args []string, stderr io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: orrery service endpoint add|ready|rm <service-id> <sandbox-id>")
	}
	if len(args) != 3 {
		return fmt.Errorf("usage: orrery service endpoint add|ready|rm <service-id> <sandbox-id>")
	}
	var (
		service *orreryclient.Service
		err     error
	)
	switch args[0] {
	case "add":
		service, err = c.AddServiceEndpoint(ctx, args[1], args[2])
	case "ready":
		service, err = c.SetServiceEndpointReady(ctx, args[1], args[2], true)
	case "rm":
		service, err = c.RemoveServiceEndpoint(ctx, args[1], args[2])
	default:
		return fmt.Errorf("unknown service endpoint command %q", args[0])
	}
	if err != nil {
		return err
	}
	return c.print(service)
}

// parsePorts splits a comma-separated port list.
func parsePorts(raw string) ([]int32, error) {
	parts := splitList(raw)
	ports := make([]int32, 0, len(parts))
	for _, part := range parts {
		port, err := strconv.Atoi(part)
		if err != nil || port < 1 || port > 65535 {
			return nil, fmt.Errorf("--ports must be comma-separated numbers between 1 and 65535, got %q", part)
		}
		ports = append(ports, int32(port))
	}
	return ports, nil
}

// splitList splits a comma-separated flag value, dropping empty entries.
func splitList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}
