package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/serve"
	"github.com/blameharry/hanrel/internal/validate"
)

// tokenBootstrapCmd creates an admin token straight in the database. The
// token alone goes to stdout; everything else goes to errOut.
func tokenBootstrapCmd(args []string, out, errOut io.Writer) error {
	fs := newFlagSet("token bootstrap")
	data := fs.String("data", "", "data directory (absolute)")
	force := fs.Bool("force", false, "create a token even while a valid one exists (the old ones keep working)")
	if pos, err := parseArgs(fs, args); err != nil {
		return err
	} else if len(pos) > 0 {
		return fmt.Errorf("%w: hanrel token bootstrap --data DIR [--force]", errUsage)
	}
	if err := checkDataDir(*data); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	plain, saved, err := serve.BootstrapToken(*data, *force)
	if errors.Is(err, serve.ErrTokenExists) {
		return fmt.Errorf("%w; if it is lost, pass --force to create another", err)
	}
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(errOut, "Admin token, shown once and stored nowhere, expires %s. Use it as HANREL_TOKEN:\n", saved.ExpiresAt.Format(time.DateOnly))
	_, err = fmt.Fprintln(out, plain)
	return err
}

// detectModeCmd prints public when the internet reaches this machine as
// api.<base-domain> on port 443, else internal, and says why on errOut. It
// fails when it cannot tell because it cannot use the port itself.
func detectModeCmd(args []string, out, errOut io.Writer) error {
	fs := newFlagSet("detect-mode")
	base := fs.String("base-domain", "", "")
	email := fs.String("email", "", "")
	ca := fs.String("ca", "", "ACME directory to ask (default: Let's Encrypt staging)")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 || *email == "" || validate.Domain(*base) != nil {
		return fmt.Errorf("%w: hanrel detect-mode --base-domain D --email E", errUsage)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	mode := "public"
	if err := proxy.Reachable(ctx, "api."+*base, *email, *ca); errors.Is(err, proxy.ErrPort) {
		return fmt.Errorf("%w (is another web server running, or is this not root?)", err)
	} else if err != nil {
		_, _ = fmt.Fprintln(errOut, err)
		mode = "internal"
	}
	_, err = fmt.Fprintln(out, mode)
	return err
}

// isDataFlag reports whether a is --data or --data=DIR (one dash works too).
func isDataFlag(a string) bool {
	name, _, _ := strings.Cut(a, "=")
	return name == "--data" || name == "-data"
}

// dnsSetLocalCmd stores the DNS provider token straight in the database.
func dnsSetLocalCmd(args []string, in io.Reader) error {
	fs := newFlagSet("dns set")
	data := fs.String("data", "", "")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("%w: hanrel dns set cloudflare --data DIR (token on stdin)", errUsage)
	}
	if err := checkDataDir(*data); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	b, err := io.ReadAll(io.LimitReader(in, 4096))
	if err != nil {
		return fmt.Errorf("read the token from stdin: %w", err)
	}
	return serve.SetDNS(*data, pos[0], strings.TrimSpace(string(b)))
}
