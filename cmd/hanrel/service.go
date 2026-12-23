package main

import (
	"flag"
	"fmt"
	"slices"
)

const serviceUsage = `service list NAME
  hanrel service create NAME SERVICE [settings] [-- COMMAND ARG...]
  hanrel service set NAME SERVICE [settings] [-- COMMAND ARG...]
  hanrel service delete NAME SERVICE
settings: --port N --health-path P --cpu-millis N --memory-mb N --pids N`

// serviceCommand runs hanrel service <verb>. Everything after "--" is the
// command, one argument each; a bare "--" goes back to the image's own.
func (c *client) serviceCommand(verb string, args []string) error {
	bad := func() error { return fmt.Errorf("%w: hanrel %s", errUsage, serviceUsage) }
	config := map[string]any{}
	if i := slices.Index(args, "--"); i >= 0 {
		config["command"] = append([]string{}, args[i+1:]...)
		args = args[:i]
	}
	fs := newFlagSet("service " + verb)
	port := fs.Int("port", 0, "")
	health := fs.String("health-path", "", "")
	cpu := fs.Int64("cpu-millis", 0, "")
	memory := fs.Int64("memory-mb", 0, "")
	pids := fs.Int64("pids", 0, "")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	values := map[string]struct {
		field string
		value any
	}{"port": {"port", *port}, "health-path": {"healthPath", *health}, "cpu-millis": {"cpuMillis", *cpu}, "memory-mb": {"memoryMB", *memory}, "pids": {"pids", *pids}}
	// Only flags that were given: 0 is a value (back to the default).
	fs.Visit(func(f *flag.Flag) { config[values[f.Name].field] = values[f.Name].value })
	want := 2
	if verb == "list" {
		want = 1
	}
	settings := verb == "create" || verb == "set"
	if len(pos) != want || (len(config) > 0 && !settings) || (verb == "set" && len(config) == 0) {
		return bad()
	}
	path := "/api/projects/" + esc(pos[0]) + "/services"
	switch verb {
	case "list":
		return c.show("GET", path, nil)
	case "create":
		return c.show("POST", path, map[string]any{"name": pos[1], "type": "web", "config": config})
	case "set":
		if err := c.show("PATCH", path+"/"+esc(pos[1]), config); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(c.errOut, "applies at the next deploy")
		return nil
	case "delete":
		return c.call("DELETE", path+"/"+esc(pos[1]), nil, nil)
	}
	return bad()
}

// projectPath is /api/projects/NAME, or its service's path when service is set.
func projectPath(name, service string) string {
	p := "/api/projects/" + esc(name)
	if service != "" {
		p += "/services/" + esc(service)
	}
	return p
}
