package main

import (
	"flag"
	"fmt"
	"strings"

	"github.com/blameharry/hanrel/internal/store"
)

const dbUsage = `db list NAME
  hanrel db create NAME DB --engine postgres|redis [--version N] [--services a,b|none] [limits]
  hanrel db set NAME DB [limits]            (restarts the database)
  hanrel db delete NAME DB [--confirm DB]
  hanrel db links NAME [--service S]
  hanrel db link NAME DB KEY [--service S] [--property url|host|port|user|password|database]
  hanrel db unlink NAME KEY [--service S]
limits: --cpu-millis N --memory-mb N --pids N`

// dbCommand runs hanrel db <verb>.
func (c *client) dbCommand(verb string, args []string) error {
	bad := fmt.Errorf("%w: hanrel %s", errUsage, dbUsage)
	want, ok := map[string]int{"list": 1, "create": 2, "set": 2, "delete": 2, "links": 1, "link": 3, "unlink": 2}[verb]
	if !ok {
		return bad
	}
	fs := newFlagSet("db " + verb)
	config := map[string]any{}
	limits := map[string]*int64{}
	var engine, version, services, confirm, service, property string
	switch verb {
	case "create", "set":
		limits = map[string]*int64{"cpu-millis": fs.Int64("cpu-millis", 0, ""), "memory-mb": fs.Int64("memory-mb", 0, ""), "pids": fs.Int64("pids", 0, "")}
		if verb == "create" {
			fs.StringVar(&engine, "engine", "", "")
			fs.StringVar(&version, "version", "", "")
			fs.StringVar(&services, "services", "", "")
		}
	case "delete":
		fs.StringVar(&confirm, "confirm", "", "")
	case "links", "link", "unlink":
		fs.StringVar(&service, "service", store.PrimaryName, "")
		if verb == "link" {
			fs.StringVar(&property, "property", "url", "")
		}
	}
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != want {
		return bad
	}
	fields := map[string]string{"cpu-millis": "cpuMillis", "memory-mb": "memoryMB", "pids": "pids"}
	fs.Visit(func(f *flag.Flag) { // only flags that were given: 0 is a value
		if v := limits[f.Name]; v != nil {
			config[fields[f.Name]] = *v
		}
	})
	base := "/api/projects/" + esc(pos[0])
	links := base + "/services/" + esc(service) + "/links"
	switch verb {
	case "list":
		return c.show("GET", base+"/databases", nil)
	case "create":
		if engine == "" {
			return bad
		}
		in := map[string]any{"name": pos[1], "engine": engine, "config": config}
		if version != "" {
			in["version"] = version
		}
		switch services {
		case "":
		case "none":
			in["services"] = []string{}
		default:
			in["services"] = strings.Split(services, ",")
		}
		if err := c.show("POST", base+"/databases", in); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(c.errOut, "starting; linked services get its URL at their next deploy")
		return nil
	case "set":
		if len(config) == 0 {
			return bad
		}
		return c.show("PATCH", base+"/databases/"+esc(pos[1]), config)
	case "delete":
		if confirm == "" {
			_, _ = fmt.Fprintf(c.errOut, "This deletes database %s of %s and all its data for good.\nType its name to go on: ", pos[1], pos[0])
			_, _ = fmt.Fscanln(c.in, &confirm) // no answer is a wrong answer
		}
		if confirm != pos[1] {
			return fmt.Errorf("not deleted: %q was not confirmed", pos[1])
		}
		return c.call("DELETE", base+"/databases/"+esc(pos[1])+"?confirm="+esc(confirm), nil, nil)
	case "links":
		return c.show("GET", links, nil)
	case "link":
		if err := c.call("PUT", links+"/"+esc(pos[2]), map[string]any{"database": pos[1], "property": property}, nil); err != nil {
			return err
		}
	case "unlink":
		if err := c.call("DELETE", links+"/"+esc(pos[1]), nil, nil); err != nil {
			return err
		}
	}
	_, _ = fmt.Fprintln(c.errOut, "applies at the next deploy")
	return nil
}
