package main

import (
	"flag"
	"fmt"
	"io"
	"strings"
)

// alertsCommand runs hanrel alerts list, add, set, test and remove.
func (c *client) alertsCommand(verb string, args []string) error {
	const base = "/api/alerts/webhooks"
	bad := fmt.Errorf("%w: hanrel alerts list | add [settings] | set ID [settings] [--url] | test ID | remove ID\nsettings: --name N --format discord|slack|json --kinds deploy,app,database,backup,cron,disk --previews (the webhook's URL is read from stdin)", errUsage)
	want, ok := map[string]int{"list": 0, "add": 0, "set": 1, "test": 1, "remove": 1}[verb]
	if !ok {
		return bad
	}
	fs := newFlagSet("alerts " + verb)
	var name, format, kinds string
	var previews, newURL bool
	if verb == "add" || verb == "set" {
		fs.StringVar(&name, "name", "", "")
		fs.StringVar(&format, "format", "", "")
		fs.StringVar(&kinds, "kinds", "", "")
		fs.BoolVar(&previews, "previews", false, "")
	}
	if verb == "set" {
		fs.BoolVar(&newURL, "url", false, "")
	}
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != want {
		return bad
	}
	in := map[string]any{}
	fs.Visit(func(f *flag.Flag) { // only what was given
		switch f.Name {
		case "name":
			in["name"] = name
		case "format":
			in["format"] = format
		case "previews":
			in["previews"] = previews
		case "kinds":
			if in["kinds"] = strings.Split(kinds, ","); kinds == "none" {
				in["kinds"] = []string{}
			}
		}
	})
	if verb == "add" || newURL {
		url, err := io.ReadAll(io.LimitReader(c.in, 4<<10))
		if err != nil {
			return err
		}
		if in["url"] = strings.TrimSpace(string(url)); in["url"] == "" {
			return fmt.Errorf("%w: give the webhook's URL on stdin: it is a secret, and stays out of argv and shell history like that", errUsage)
		}
	}
	switch verb {
	case "list":
		return c.show("GET", base, nil)
	case "add":
		return c.show("POST", base, in)
	case "set":
		if len(in) == 0 {
			return bad
		}
		return c.show("PATCH", base+"/"+esc(pos[0]), in)
	case "test":
		if err := c.call("POST", base+"/"+esc(pos[0])+"/test", nil, nil); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(c.errOut, "sent, and it was taken")
		return nil
	}
	return c.call("DELETE", base+"/"+esc(pos[0]), nil, nil)
}
