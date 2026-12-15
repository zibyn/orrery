package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	orreryclient "github.com/zibyn/orrery/client"
)

// The external CLI speaks only the public REST API.
type fileConfig struct {
	APIURL string `json:"api_url"`
	Token  string `json:"token"`
}

// ctx is the process-wide context for API calls; the CLI has no cancellation.
var ctx = context.Background()

// client pairs the SDK with the writer command output goes to.
type client struct {
	*orreryclient.Client
	out io.Writer
}

func newClient(base, token string, out io.Writer) *client {
	return &client{Client: orreryclient.New(base, token), out: out}
}

func Run(args []string, stdout, stderr io.Writer) int {
	global := flag.NewFlagSet("orrery", flag.ContinueOnError)
	global.SetOutput(stderr)
	configPath := global.String("config", "", "path to the config file")
	apiURL := global.String("api-url", "", "API base URL")
	token := global.String("token", "", "API token")
	if err := global.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			usage(stderr)
			return 0
		}
		return 2
	}
	rest := global.Args()
	if len(rest) == 0 || rest[0] == "help" {
		usage(stderr)
		return 0
	}

	path := resolveConfigPath(*configPath)
	// login writes the config, so an explicit path that does not exist yet is
	// fine for it and an error for every other command.
	required := *configPath != "" && rest[0] != "login"
	fc, err := loadConfig(path, required)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	base := firstNonEmpty(*apiURL, os.Getenv("ORRERY_SANDBOX_API_URL"), os.Getenv("ORRERY_URL"), fc.APIURL, "http://localhost:8080")
	if rest[0] == "login" {
		if err := runLogin(base, path, rest[1:], stdout, stderr); err != nil {
			fmt.Fprintln(stderr, "error:", err)
			return 1
		}
		return 0
	}
	tok := firstNonEmpty(*token, os.Getenv("ORRERY_SANDBOX_TOKEN"), fc.Token)
	if tok == "" {
		fmt.Fprintf(stderr, "error: no API token configured; set ORRERY_SANDBOX_TOKEN, pass --token, or write one to %s\n", path)
		return 1
	}
	c := newClient(base, tok, stdout)

	switch rest[0] {
	case "user":
		err = runUser(c, rest[1:], stderr)
	case "token":
		err = runToken(c, rest[1:], stderr)
	case "secret":
		err = runSecret(c, rest[1:], stderr)
	case "template":
		err = runTemplate(c, rest[1:], stderr)
	case "audit":
		err = runAudit(c, rest[1:], stderr)
	case "sandbox":
		err = runSandbox(c, rest[1:], stderr)
	case "exec":
		err = runExec(c, rest[1:], stderr)
	case "shell":
		err = runShell(c, rest[1:], stderr)
	case "files":
		err = runFiles(c, rest[1:], stderr)
	case "volume":
		err = runVolume(c, rest[1:], stderr)
	case "service":
		err = runService(c, rest[1:], stderr)
	case "node":
		err = runNode(c, rest[1:], stderr)
	case "port-forward":
		err = runPortForward(c, rest[1:])
	case "mcp":
		err = runMCP(c, rest[1:], stderr)
	default:
		err = fmt.Errorf("unknown command %q", rest[0])
	}
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	return 0
}

func usage(w io.Writer) {
	fmt.Fprint(w, `usage: orrery [global flags] <command> [flags]

commands:
  login            log in through the Web console and store an API Token
  user list|get|update|delete|quota
  token list|create|revoke
  secret set [--file PATH] <name>   write a value from stdin or a file
  secret list
  secret rm <name>
  template import <name> <ref:tag|ref@sha256:…> [--auth-secret NAME]
                                    import an image and follow it to a terminal state
  template build <name> -f Dockerfile [--base TEMPLATE]
                   [--context name=volume ...] [--secret id=secret ...]
                                    build a Template and follow its log; with --base,
                                    -f holds only the build steps (no FROM)
  template ls
  template rm <name-or-id>
  template versions <name-or-id>
  template current <name-or-id> [<version-id>]
                                    show or move the current version
  audit list
  sandbox commit <sandbox-id>      commit the filesystem and Volumes off the Node, and wait
  sandbox bindings [--limit N] [--cursor C] <sandbox-id>
                                    list a Sandbox's Service Bindings
  sandbox bind <sandbox-id> <service-id>
                                    bind a Service to a Sandbox
  sandbox unbind <sandbox-id> <service-id>
                                    remove a Sandbox's Service Binding
  service create [--ports PORT[,PORT...]] <name> [--allowed-consumers ID[,ID...]]
                                    create a Service
  service ls [--limit N] [--cursor C]
  service get|rm <service-id>
  service endpoint add|ready|rm <service-id> <sandbox-id>
                                    add, mark ready, or remove a Service Endpoint
  exec run|cancel
  shell <sandbox-id> [-- argv...]   open an interactive terminal
  files ls <sandbox-id> [path]      list a Sandbox directory
  files cp <src> <dst>              copy a file to or from <sandbox-id>:<path>
  volume create [--mode rw|ro] <name>
  volume ls
  volume rm <volume> <path>         delete a path from the Volume head
  volume push <dir> <volume>[:<path>]
                                    upload a directory as a new head
  volume pull <volume>[:<path>] <dir>
                                    download the head into a directory
  node pause|resume|delete <id>     admin: pause, resume or delete a Node
  node declare-lost <id>            declare an unreachable Node lost (admin)
  port-forward <sandbox-id> [LOCAL:]REMOTE
                                    tunnel a local TCP port to a Sandbox port
  mcp                              serve the MCP Tool API over stdio

global flags:
  --config PATH    config file (default $ORRERY_SANDBOX_CONFIG or $XDG_CONFIG_HOME/orrery/config.json)
  --api-url URL    API base URL (default $ORRERY_SANDBOX_API_URL or the config file)
  --token TOKEN    API token (default $ORRERY_SANDBOX_TOKEN or the config file)

examples:
  orrery login
  orrery user list
  orrery token create --name ci --scope read_only
  orrery secret set --file npm-token.txt NPM_TOKEN
  orrery secret list
  orrery secret rm NPM_TOKEN
  orrery audit list --action token.create --limit 20
  orrery sandbox commit <sandbox-id>
  orrery service create --ports 5432 postgres
  orrery service endpoint add <service-id> <sandbox-id>
  orrery service endpoint ready <service-id> <sandbox-id>
  orrery sandbox bind <sandbox-id> <service-id>
  orrery sandbox bindings <sandbox-id>
  orrery sandbox unbind <sandbox-id> <service-id>
  orrery exec run <sandbox-id> -- uname -a
  orrery exec cancel <exec-id>
  orrery shell <sandbox-id> -- /bin/bash
  orrery files ls <sandbox-id> src
  orrery files cp ./config.toml <sandbox-id>:src/config.toml
  orrery files cp <sandbox-id>:out/report.txt .
  orrery port-forward <sandbox-id> 8080:3000

note:
  Service is the recommended way to connect a Sandbox to a dependency.
`)
}

// runLogin gets the CLI a named API Token through a device login:
// it prints a console link and a short code, the User approves it in any
// browser, and the CLI polls until the server hands over the token. It never
// opens a browser itself, since the CLI usually runs on a remote machine.
func runLogin(base, configPath string, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("usage: orrery login")
	}
	anon := orreryclient.New(base, "")
	login, err := anon.StartCLILogin(ctx)
	if err != nil {
		return fmt.Errorf("start login: %w", err)
	}
	fmt.Fprintf(stderr, "Open this link in a browser and approve the login:\n\n  %s?code=%s\n\nCheck that the page shows the code %s.\nWaiting for approval...\n",
		login.VerificationURI, url.QueryEscape(login.UserCode), login.UserCode)
	deadline := time.Now().Add(time.Duration(login.ExpiresIn) * time.Second)
	var token string
	for token == "" {
		if time.Now().After(deadline) {
			return fmt.Errorf("the login expired before it was approved; run orrery login again")
		}
		time.Sleep(time.Duration(login.Interval) * time.Second)
		poll, err := anon.PollCLILogin(ctx, login.DeviceCode)
		if err != nil {
			return fmt.Errorf("poll login: %w", err)
		}
		token = poll.Token
	}
	me, err := orreryclient.New(base, token).Me(ctx)
	if err != nil {
		return fmt.Errorf("the new token was rejected: %w", err)
	}
	if err := writeConfig(configPath, fileConfig{APIURL: base, Token: token}); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "logged in as %s; token written to %s\n", me.Name, configPath)
	return nil
}

func writeConfig(path string, fc fileConfig) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	data, err := json.MarshalIndent(fc, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("write config %s: %w", path, err)
	}
	return os.Chmod(path, 0o600)
}

func resolveConfigPath(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if v := os.Getenv("ORRERY_SANDBOX_CONFIG"); v != "" {
		return v
	}
	if v := os.Getenv("XDG_CONFIG_HOME"); v != "" {
		return filepath.Join(v, "orrery", "config.json")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "orrery.json"
	}
	return filepath.Join(home, ".config", "orrery", "config.json")
}

func loadConfig(path string, required bool) (fileConfig, error) {
	var fc fileConfig
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && !required {
			return fc, nil
		}
		return fc, fmt.Errorf("read config %s: %w", path, err)
	}
	if err := json.Unmarshal(data, &fc); err != nil {
		return fc, fmt.Errorf("parse config %s: %w", path, err)
	}
	return fc, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// print writes v as indented JSON, matching the server's own shape.
func (c *client) print(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	var decoded any
	if err := json.Unmarshal(data, &decoded); err != nil {
		_, writeErr := c.out.Write(data)
		return writeErr
	}
	enc := json.NewEncoder(c.out)
	enc.SetIndent("", "  ")
	return enc.Encode(decoded)
}

func runUser(c *client, args []string, stderr io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: orrery user list|get|create|update|delete|quota")
	}
	switch args[0] {
	case "list":
		fs := flag.NewFlagSet("user list", flag.ContinueOnError)
		fs.SetOutput(stderr)
		limit := fs.Int("limit", 0, "page size (1-200)")
		cursor := fs.String("cursor", "", "page cursor")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		page, err := c.ListUsers(ctx, *limit, *cursor)
		if err != nil {
			return err
		}
		return c.print(page)
	case "get":
		fs := flag.NewFlagSet("user get", flag.ContinueOnError)
		fs.SetOutput(stderr)
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return fmt.Errorf("usage: orrery user get <id|me>")
		}
		id := fs.Arg(0)
		var (
			user *orreryclient.User
			err  error
		)
		if id == "me" {
			user, err = c.Me(ctx)
		} else {
			user, err = c.GetUser(ctx, id)
		}
		if err != nil {
			return err
		}
		return c.print(user)
	case "update":
		fs := flag.NewFlagSet("user update", flag.ContinueOnError)
		fs.SetOutput(stderr)
		name := fs.String("name", "", "username")
		email := fs.String("email", "", "email (empty string clears it)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return fmt.Errorf("usage: orrery user update <id> [flags]")
		}
		var req orreryclient.UpdateUserRequest
		set := map[string]bool{}
		fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
		if set["name"] {
			req.Name = name
		}
		if set["email"] {
			req.Email = email
		}
		user, err := c.UpdateUser(ctx, fs.Arg(0), req)
		if err != nil {
			return err
		}
		return c.print(user)
	case "delete":
		fs := flag.NewFlagSet("user delete", flag.ContinueOnError)
		fs.SetOutput(stderr)
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return fmt.Errorf("usage: orrery user delete <id>")
		}
		user, err := c.DeleteUser(ctx, fs.Arg(0))
		if err != nil {
			return err
		}
		return c.print(user)
	case "quota":
		fs := flag.NewFlagSet("user quota", flag.ContinueOnError)
		fs.SetOutput(stderr)
		gpus := fs.Int("gpus", -1, "GPU quota")
		sandboxes := fs.Int("sandboxes", -1, "Sandbox quota")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return fmt.Errorf("usage: orrery user quota <id> --gpus N --sandboxes N")
		}
		if *gpus < 0 || *sandboxes < 0 {
			return fmt.Errorf("--gpus and --sandboxes are required and must be non-negative")
		}
		user, err := c.SetUserQuota(ctx, fs.Arg(0), int32(*gpus), int32(*sandboxes))
		if err != nil {
			return err
		}
		return c.print(user)
	default:
		return fmt.Errorf("unknown user command %q", args[0])
	}
}

func runToken(c *client, args []string, stderr io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: orrery token list|create|revoke|<provider>")
	}
	switch args[0] {
	case "list":
		fs := flag.NewFlagSet("token list", flag.ContinueOnError)
		fs.SetOutput(stderr)
		limit := fs.Int("limit", 0, "page size (1-200)")
		cursor := fs.String("cursor", "", "page cursor")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		page, err := c.ListTokens(ctx, *limit, *cursor)
		if err != nil {
			return err
		}
		return c.print(page)
	case "create":
		fs := flag.NewFlagSet("token create", flag.ContinueOnError)
		fs.SetOutput(stderr)
		name := fs.String("name", "", "token name")
		scope := fs.String("scope", "user", "read_only, user, or admin")
		expiresAt := fs.String("expires-at", "", "RFC 3339 expiry")
		idem := fs.String("idempotency-key", "", "idempotency key")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *name == "" {
			return fmt.Errorf("--name is required")
		}
		req := orreryclient.TokenRequest{Name: *name, Scope: *scope}
		if *expiresAt != "" {
			t, err := time.Parse(time.RFC3339, *expiresAt)
			if err != nil {
				return fmt.Errorf("--expires-at must be RFC 3339: %w", err)
			}
			req.ExpiresAt = &t
		}
		token, err := c.CreateToken(ctx, req, *idem)
		if err != nil {
			return err
		}
		return c.print(token)
	case "revoke":
		fs := flag.NewFlagSet("token revoke", flag.ContinueOnError)
		fs.SetOutput(stderr)
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return fmt.Errorf("usage: orrery token revoke <id>")
		}
		token, err := c.RevokeToken(ctx, fs.Arg(0))
		if err != nil {
			return err
		}
		return c.print(token)
	default:
		return fmt.Errorf("unknown token command %q", args[0])
	}
}

func runSecret(c *client, args []string, stderr io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: orrery secret set|list|rm")
	}
	switch args[0] {
	case "set":
		fs := flag.NewFlagSet("secret set", flag.ContinueOnError)
		fs.SetOutput(stderr)
		file := fs.String("file", "", "read the value from this file instead of stdin")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return fmt.Errorf("usage: orrery secret set [--file PATH] <name>")
		}
		value, err := readSecretValue(*file)
		if err != nil {
			return err
		}
		secret, err := c.PutSecret(ctx, fs.Arg(0), value)
		if err != nil {
			return err
		}
		return c.print(secret)
	case "list":
		fs := flag.NewFlagSet("secret list", flag.ContinueOnError)
		fs.SetOutput(stderr)
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		page, err := c.ListSecrets(ctx, 0, "")
		if err != nil {
			return err
		}
		return c.print(page)
	case "rm":
		fs := flag.NewFlagSet("secret rm", flag.ContinueOnError)
		fs.SetOutput(stderr)
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return fmt.Errorf("usage: orrery secret rm <name>")
		}
		secret, err := c.DeleteSecret(ctx, fs.Arg(0))
		if err != nil {
			return err
		}
		return c.print(secret)
	default:
		return fmt.Errorf("unknown secret command %q", args[0])
	}
}

// readSecretValue reads the value from a file or stdin. One trailing line
// ending is dropped, as with a value piped from echo; the value never comes
// from argv (#74).
func readSecretValue(path string) (string, error) {
	var (
		data []byte
		err  error
	)
	if path == "" {
		data, err = io.ReadAll(os.Stdin)
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return "", err
	}
	value := strings.TrimSuffix(string(data), "\n")
	value = strings.TrimSuffix(value, "\r")
	return value, nil
}

func runAudit(c *client, args []string, stderr io.Writer) error {
	if len(args) > 0 && args[0] == "list" {
		args = args[1:]
	}
	fs := flag.NewFlagSet("audit list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	actor := fs.String("actor", "", "User id or name")
	action := fs.String("action", "", "action, e.g. user.create")
	target := fs.String("target", "", "target id")
	targetType := fs.String("target-type", "", "target type, e.g. user")
	from := fs.String("from", "", "RFC 3339 lower bound")
	to := fs.String("to", "", "RFC 3339 upper bound")
	limit := fs.Int("limit", 0, "page size (1-200)")
	cursor := fs.String("cursor", "", "page cursor")
	if err := fs.Parse(args); err != nil {
		return err
	}
	page, err := c.ListAudit(ctx, orreryclient.AuditParams{
		Actor: *actor, Action: *action, Target: *target, TargetType: *targetType,
		From: *from, To: *to, Limit: *limit, Cursor: *cursor,
	})
	if err != nil {
		return err
	}
	return c.print(page)
}
