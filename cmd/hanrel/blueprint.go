package main

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/blameharry/hanrel/internal/blueprint"
	"github.com/blameharry/hanrel/internal/store"
)

// checkBlueprint parses a hanrel.yaml the way the server does.
func checkBlueprint(args []string, out io.Writer) error {
	path := blueprint.Name
	switch len(args) {
	case 0:
	case 1:
		path = args[0]
	default:
		return fmt.Errorf("%w: hanrel blueprint check [FILE]", errUsage)
	}
	data, err := os.ReadFile(path) //nolint:gosec // the user names their own file
	if err != nil {
		return err
	}
	f, err := blueprint.Parse(data)
	if err != nil {
		return err
	}
	for _, s := range f.Services {
		if _, err := fmt.Fprintf(out, "%s (%s)\n", s.Name, s.Type); err != nil {
			return err
		}
	}
	return nil
}

// release applies hanrel.yaml and deploys every service of a project. It
// fails if any deploy has failed by the time it returns.
func (c *client) release(project string, in map[string]string, wait bool) error {
	var res struct {
		Deploys []store.Deploy
		Left    []string
	}
	if err := c.call("POST", projectPath(project, "")+"/releases", in, &res); err != nil {
		return err
	}
	for _, name := range res.Left {
		_, _ = fmt.Fprintf(c.errOut, "%s is not in hanrel.yaml any more: it runs on as it is and can be edited; hanrel service delete removes it\n", name)
	}
	return c.follow(res.Deploys, wait)
}

// follow prints started deploys, or waits for all of them.
func (c *client) follow(deps []store.Deploy, wait bool) error {
	if !wait {
		if err := c.print(deps); err != nil {
			return err
		}
	}
	var errs []error
	for _, dep := range deps {
		if wait {
			errs = append(errs, c.wait(dep.ID))
		} else if dep.Status == "failed" {
			errs = append(errs, fmt.Errorf("deploy %s failed: %s", dep.ID, dep.Error))
		}
	}
	return errors.Join(errs...)
}
