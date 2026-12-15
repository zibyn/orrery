package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	orreryclient "github.com/zibyn/orrery/client"
)

// template import|ls|rm|versions|current (api.md §3). Imports are
// asynchronous, so `import` follows the version to its terminal state.
func runTemplate(c *client, args []string, stderr io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: orrery template build|import|ls|rm|versions|current")
	}
	switch args[0] {
	case "build":
		return runTemplateBuild(c, args[1:], stderr)
	case "import":
		return runTemplateImport(c, args[1:])
	case "ls":
		fs := flag.NewFlagSet("template ls", flag.ContinueOnError)
		fs.SetOutput(stderr)
		limit := fs.Int("limit", 0, "page size (1-200)")
		cursor := fs.String("cursor", "", "page cursor")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		page, err := c.ListTemplates(ctx, *limit, *cursor)
		if err != nil {
			return err
		}
		return c.print(page)
	case "rm":
		fs := flag.NewFlagSet("template rm", flag.ContinueOnError)
		fs.SetOutput(stderr)
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return fmt.Errorf("usage: orrery template rm <name-or-id>")
		}
		id, err := resolveTemplateID(c, fs.Arg(0))
		if err != nil {
			return err
		}
		template, err := c.DeleteTemplate(ctx, id)
		if err != nil {
			return err
		}
		return c.print(template)
	case "versions":
		fs := flag.NewFlagSet("template versions", flag.ContinueOnError)
		fs.SetOutput(stderr)
		limit := fs.Int("limit", 0, "page size (1-200)")
		cursor := fs.String("cursor", "", "page cursor")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return fmt.Errorf("usage: orrery template versions <name-or-id>")
		}
		id, err := resolveTemplateID(c, fs.Arg(0))
		if err != nil {
			return err
		}
		page, err := c.ListTemplateVersions(ctx, id, *limit, *cursor)
		if err != nil {
			return err
		}
		return c.print(page)
	case "current":
		fs := flag.NewFlagSet("template current", flag.ContinueOnError)
		fs.SetOutput(stderr)
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() < 1 || fs.NArg() > 2 {
			return fmt.Errorf("usage: orrery template current <name-or-id> [<version-id>]")
		}
		id, err := resolveTemplateID(c, fs.Arg(0))
		if err != nil {
			return err
		}
		if fs.NArg() == 2 {
			template, err := c.SetTemplateCurrent(ctx, id, fs.Arg(1))
			if err != nil {
				return err
			}
			return c.print(template)
		}
		return showTemplateCurrent(c, id)
	default:
		return fmt.Errorf("unknown template command %q", args[0])
	}
}

func runTemplateBuild(c *client, args []string, stderr io.Writer) error {
	// The command takes the name first (`template build <name> -f …`), so the
	// standard flag package would stop at the first positional. Parse the
	// small option set by hand, as `template import` does.
	var file, base, idem string
	var noFollow bool
	var contextFlags, secretFlags stringList
	var positional []string
	value := func(i *int, inline, name string) (string, error) {
		if inline != "" {
			return inline, nil
		}
		if *i+1 >= len(args) {
			return "", fmt.Errorf("%s needs a value", name)
		}
		*i++
		return args[*i], nil
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		var inline string
		if key, val, ok := strings.Cut(arg, "="); ok && strings.HasPrefix(key, "--") {
			arg, inline = key, val
		}
		var err error
		switch arg {
		case "-f", "--file":
			file, err = value(&i, inline, arg)
		case "--base":
			base, err = value(&i, inline, arg)
		case "--context":
			var v string
			if v, err = value(&i, inline, arg); err == nil {
				contextFlags = append(contextFlags, v)
			}
		case "--secret":
			var v string
			if v, err = value(&i, inline, arg); err == nil {
				secretFlags = append(secretFlags, v)
			}
		case "--idempotency-key":
			idem, err = value(&i, inline, arg)
		case "--no-follow":
			noFollow = true
		default:
			positional = append(positional, args[i])
		}
		if err != nil {
			return err
		}
	}
	if len(positional) != 1 || file == "" {
		return fmt.Errorf("usage: orrery template build <name> -f Dockerfile [--base TEMPLATE] [--context name=volume ...] [--secret id=secret ...] (with --base, -f holds only the build steps, no FROM)")
	}
	dockerfile := []byte(nil)
	if file == "-" {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		dockerfile = data
	} else {
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		dockerfile = data
	}
	build := &orreryclient.TemplateBuild{Dockerfile: string(dockerfile)}
	if base != "" {
		build.Base = &base
	}
	contexts := map[string]string{}
	for _, raw := range contextFlags {
		name, value, ok := strings.Cut(raw, "=")
		if !ok || name == "" || value == "" {
			return fmt.Errorf("--context must be name=volume, got %q", raw)
		}
		contexts[name] = value
	}
	if len(contexts) > 0 {
		build.Contexts = contexts
	}
	secrets := map[string]string{}
	for _, raw := range secretFlags {
		id, value, ok := strings.Cut(raw, "=")
		if !ok || id == "" || value == "" {
			return fmt.Errorf("--secret must be id=secret_name, got %q", raw)
		}
		secrets[id] = value
	}
	if len(secrets) > 0 {
		build.Secrets = secrets
	}
	templateID, err := ensureTemplate(c, positional[0])
	if err != nil {
		return err
	}
	version, err := c.CreateTemplateVersion(ctx, templateID,
		orreryclient.TemplateVersionRequest{Build: build}, idem)
	if err != nil {
		return err
	}
	if noFollow {
		return c.print(version)
	}
	if version.BuildExecID != nil {
		// The build log is a normal Exec log (api.md §3).
		if _, err := c.FollowOutput(ctx, *version.BuildExecID, c.out, stderr); err != nil {
			return err
		}
	}
	final, err := pollTemplateVersion(c, templateID, version.ID)
	if err != nil {
		return err
	}
	return printTemplateVersion(c, final)
}

// pollTemplateVersion waits for a terminal state and returns the final
// version.
func pollTemplateVersion(c *client, templateID, versionID string) (*orreryclient.TemplateVersion, error) {
	deadline := time.Now().Add(time.Hour)
	for {
		version, err := c.GetTemplateVersion(ctx, templateID, versionID)
		if err != nil {
			return nil, err
		}
		if version.State != "building" {
			return version, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("TemplateVersion %s is still building", versionID)
		}
		time.Sleep(time.Second)
	}
}

func runTemplateImport(c *client, args []string) error {
	authSecret := ""
	var positional []string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--auth-secret":
			if i+1 >= len(args) {
				return fmt.Errorf("--auth-secret needs a Secret name")
			}
			authSecret = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--auth-secret="):
			authSecret = strings.TrimPrefix(args[i], "--auth-secret=")
		default:
			positional = append(positional, args[i])
		}
	}
	if len(positional) != 2 {
		return fmt.Errorf("usage: orrery template import <name> <ref:tag|ref@sha256:…> [--auth-secret NAME]")
	}
	name, ref := positional[0], positional[1]
	templateID, err := ensureTemplate(c, name)
	if err != nil {
		return err
	}
	imp := &orreryclient.TemplateImport{Ref: ref}
	if authSecret != "" {
		imp.AuthSecret = &authSecret
	}
	version, err := c.CreateTemplateVersion(ctx, templateID,
		orreryclient.TemplateVersionRequest{Import: imp}, "")
	if err != nil {
		return err
	}
	final, err := pollTemplateVersion(c, templateID, version.ID)
	if err != nil {
		return err
	}
	return printTemplateVersion(c, final)
}

// ensureTemplate finds the caller's Template by name or creates it.
func ensureTemplate(c *client, name string) (string, error) {
	if id, err := findTemplateByName(c, name, true); err == nil {
		return id, nil
	}
	template, err := c.CreateTemplate(ctx, name, "")
	if err == nil {
		return template.ID, nil
	}
	var problem *orreryclient.Error
	if errors.As(err, &problem) && problem.Status == http.StatusConflict {
		return findTemplateByName(c, name, true)
	}
	return "", err
}

// resolveTemplateID accepts an id or a name. A name prefers the caller's own
// Template, then falls back to a platform one.
func resolveTemplateID(c *client, ref string) (string, error) {
	if _, err := uuid.Parse(ref); err == nil {
		return ref, nil
	}
	if id, err := findTemplateByName(c, ref, true); err == nil {
		return id, nil
	}
	return findTemplateByName(c, ref, false)
}

func findTemplateByName(c *client, name string, ownOnly bool) (string, error) {
	cursor := ""
	for {
		page, err := c.ListTemplates(ctx, 200, cursor)
		if err != nil {
			return "", err
		}
		for _, tpl := range page.Items {
			if tpl.Name != name {
				continue
			}
			if ownOnly && tpl.OwnerID == nil {
				continue
			}
			if !ownOnly && tpl.OwnerID != nil {
				continue
			}
			return tpl.ID, nil
		}
		if page.NextCursor == nil {
			return "", fmt.Errorf("no such Template %q", name)
		}
		cursor = *page.NextCursor
	}
}

func showTemplateCurrent(c *client, templateID string) error {
	template, err := c.GetTemplate(ctx, templateID)
	if err != nil {
		return err
	}
	if template.CurrentVersionID == nil {
		return c.print(template)
	}
	version, err := c.GetTemplateVersion(ctx, templateID, *template.CurrentVersionID)
	if err != nil {
		return err
	}
	return c.print(version)
}

// printTemplateVersion prints the final version and fails when it did not
// become ready.
func printTemplateVersion(c *client, version *orreryclient.TemplateVersion) error {
	if err := c.print(version); err != nil {
		return err
	}
	if version.State != "ready" {
		cause := ""
		if version.Cause != nil {
			cause = ": " + *version.Cause
		}
		return fmt.Errorf("TemplateVersion %s ended %s%s", version.ID, version.State, cause)
	}
	return nil
}
