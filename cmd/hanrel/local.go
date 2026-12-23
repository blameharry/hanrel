package main

import (
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/blameharry/hanrel/internal/serve"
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
