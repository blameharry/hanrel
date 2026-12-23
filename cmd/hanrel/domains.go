package main

import "fmt"

// domainsCommand runs hanrel domains add, list, verify, remove and release.
func (c *client) domainsCommand(sub string, args []string) error {
	fs := newFlagSet("domains " + sub)
	challenge := ""
	if sub == "add" {
		fs.StringVar(&challenge, "challenge", "", "")
	}
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	base := func() string { return "/api/projects/" + esc(pos[0]) + "/domains" }
	switch {
	case sub == "add" && len(pos) == 2:
		var d struct {
			Host   string
			Record struct{ Type, Name, Value string }
		}
		if err := c.call("POST", base(), map[string]string{"host": pos[1], "challenge": challenge}, &d); err != nil {
			return err
		}
		_, err := fmt.Fprintf(c.out, "Create this DNS record, then run hanrel domains verify %s %s:\n\n  %s  %s  %s\n\nAnd point %s at this server with an A, AAAA or CNAME record.\n", pos[0], d.Host, d.Record.Type, d.Record.Name, d.Record.Value, d.Host)
		return err
	case sub == "list" && len(pos) == 1:
		return c.show("GET", base(), nil)
	case sub == "verify" && len(pos) == 2:
		return c.show("POST", base()+"/"+esc(pos[1])+"/verify", nil)
	case sub == "remove" && len(pos) == 2:
		return c.call("DELETE", base()+"/"+esc(pos[1]), nil, nil)
	}
	if sub == "release" && len(pos) == 1 {
		return c.call("DELETE", "/api/domains/"+esc(pos[0]), nil, nil)
	}
	return fmt.Errorf("%w: hanrel domains add NAME HOST [--challenge http-01|dns-01] | list NAME | verify NAME HOST | remove NAME HOST | release HOST", errUsage)
}
