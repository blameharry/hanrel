package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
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

// snapshotCmd copies the database to one new file, consistent even while
// serve runs. hanrel update keeps such a copy to go back to.
func snapshotCmd(args []string) error {
	fs := newFlagSet("snapshot")
	data := fs.String("data", "", "")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || checkDataDir(*data) != nil {
		return fmt.Errorf("%w: hanrel snapshot --data DIR FILE", errUsage)
	}
	return serve.Snapshot(*data, pos[0])
}

// updateScript is the installed release's own installer: it verifies the new
// release exactly like a first install.
const updateScript = "/usr/local/lib/hanrel/current/install/install.sh"

// updateCmd replaces this installation by a newer release. Only an admin
// runs it, as root: hanrel serve cannot, so a compromised one cannot either.
func updateCmd(args []string, out, errOut io.Writer) error {
	if os.Geteuid() != 0 {
		return errors.New("update replaces files that belong to root: run sudo hanrel update")
	}
	if _, err := os.Stat(updateScript); err != nil {
		return errors.New("this hanrel was not installed by its installer, so update it the way you installed it")
	}
	cmd := exec.Command("/bin/sh", append([]string{updateScript, "update"}, args...)...) //nolint:gosec // G204: a root owned script run by root, args passed separately
	// The script outlives its terminal: it writes to pipes this process
	// drains, and only it decides when Ctrl-C (sent to both) may stop it.
	cmd.Stdout, cmd.Stderr = lossy{out}, lossy{errOut}
	signal.Ignore(syscall.SIGHUP, syscall.SIGPIPE)
	signal.Notify(make(chan os.Signal, 1), os.Interrupt, syscall.SIGTERM)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("update: %w", err)
	}
	return nil
}

// lossy drops what a closed terminal refuses.
type lossy struct{ w io.Writer }

func (l lossy) Write(p []byte) (int, error) {
	_, _ = l.w.Write(p)
	return len(p), nil
}
