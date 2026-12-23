package main

import (
	"flag"
	"fmt"
	"slices"
)

const serviceUsage = `service list NAME
  hanrel service create NAME SERVICE [--type web|private|worker|cron|static] [settings] [-- COMMAND ARG...]
  hanrel service set NAME SERVICE [settings] [-- COMMAND ARG...]
  hanrel service set NAME SERVICE --preview-seed -- COMMAND ARG...
  hanrel service delete NAME SERVICE [--delete-disk]
settings: --port N --health-path P --cpu-millis N --memory-mb N --pids N
          --root-dir DIR --dockerfile FILE --drain-seconds N --disk-path PATH
          --sleep auto|on|off   --next-cache-redis DATABASE (Next.js; "" is the default, no Redis)
          --schedule "M H DOM MON DOW" --timeout-seconds N --previews (cron)   --publish-path DIR (static)`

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
	root := fs.String("root-dir", "", "")
	dockerfile := fs.String("dockerfile", "", "")
	drain := fs.Int("drain-seconds", 0, "")
	disk := fs.String("disk-path", "", "")
	schedule := fs.String("schedule", "", "")
	timeout := fs.Int("timeout-seconds", 0, "")
	publish := fs.String("publish-path", "", "")
	previews := fs.Bool("previews", false, "")
	sleep := fs.String("sleep", "", "")
	nextRedis := fs.String("next-cache-redis", "", "")
	typ, deleteDisk := "web", false
	if verb == "create" {
		fs.StringVar(&typ, "type", typ, "")
	}
	if verb == "delete" {
		fs.BoolVar(&deleteDisk, "delete-disk", false, "")
	}
	seed := fs.Bool("preview-seed", false, "")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if *seed { // what follows "--" is the seed command, not the service's
		argv, ok := config["command"]
		if !ok {
			return bad()
		}
		delete(config, "command")
		config["previewSeed"] = argv
	}
	if *sleep == "auto" {
		*sleep = "" // the default: previews sleep, production does not
	}
	values := map[string]struct {
		field string
		value any
	}{"port": {"port", *port}, "health-path": {"healthPath", *health}, "cpu-millis": {"cpuMillis", *cpu}, "memory-mb": {"memoryMB", *memory}, "pids": {"pids", *pids},
		"root-dir": {"rootDir", *root}, "dockerfile": {"dockerfile", *dockerfile}, "drain-seconds": {"drainSeconds", *drain}, "disk-path": {"diskPath", *disk},
		"schedule": {"schedule", *schedule}, "timeout-seconds": {"timeoutSeconds", *timeout}, "publish-path": {"publishPath", *publish}, "previews": {"previews", *previews}, "sleep": {"sleep", *sleep}, "next-cache-redis": {"nextCacheRedis", *nextRedis}}
	// Only flags that were given: 0 is a value (back to the default).
	fs.Visit(func(f *flag.Flag) {
		if v, ok := values[f.Name]; ok {
			config[v.field] = v.value
		}
	})
	want := 2
	if verb == "list" {
		want = 1
	}
	settings := verb == "create" || verb == "set"
	if len(pos) != want || (len(config) > 0 && !settings) || (verb == "set" && len(config) == 0) {
		return bad()
	}
	if *nextRedis != "" {
		_, _ = fmt.Fprintf(c.errOut, "warning: a full Redis evicts any key with a TTL. If the app keeps sessions or other data of its own in %s, visitors can push them out through the cache. Give the cache a Redis of its own.\n", *nextRedis)
	}
	path := "/api/projects/" + esc(pos[0]) + "/services"
	switch verb {
	case "list":
		return c.show("GET", path, nil)
	case "create":
		return c.show("POST", path, map[string]any{"name": pos[1], "type": typ, "config": config})
	case "set":
		if err := c.show("PATCH", path+"/"+esc(pos[1]), config); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(c.errOut, "applies at the next deploy")
		return nil
	case "delete":
		path += "/" + esc(pos[1])
		if deleteDisk {
			path += "?deleteDisk=true"
		}
		return c.call("DELETE", path, nil, nil)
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
