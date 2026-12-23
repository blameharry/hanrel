package main

import (
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/blameharry/hanrel/internal/store"
)

const dbUsage = `db list NAME
  hanrel db preview-servers NAME
  hanrel db create NAME DB --engine postgres|redis [--version N] [--services a,b|none] [--from-backup ID] [settings]
  hanrel db set NAME DB [settings]          (a changed limit restarts the database)
  hanrel db delete NAME DB [--confirm DB] [--skip-final-backup]
  hanrel db links NAME [--service S]
  hanrel db link NAME DB KEY [--service S] [--property url|host|port|user|password|database]
  hanrel db unlink NAME KEY [--service S]
  hanrel db backup NAME DB
  hanrel db backups NAME [DB]
  hanrel db restore NAME DB BACKUP_ID [--confirm DB]
  hanrel db restores NAME DB
  hanrel db delete-backup NAME BACKUP_ID
  hanrel db kept
  hanrel db delete-kept BACKUP_ID [--confirm BACKUP_ID] [--keep-copy]
  hanrel db volumes NAME DB
  hanrel db delete-volume NAME DB VOLUME [--confirm DB]
  hanrel db bucket NAME [--remove | --endpoint https://HOST --region R --bucket B --access-key K [--prefix P]] (secret key on stdin)
settings: --cpu-millis N --memory-mb N --pids N --backups N --preview-copy=true|false`

// dbCommand runs hanrel db <verb>.
func (c *client) dbCommand(verb string, args []string) error {
	bad := fmt.Errorf("%w: hanrel %s", errUsage, dbUsage)
	want, ok := map[string]int{"list": 1, "preview-servers": 1, "create": 2, "set": 2, "delete": 2, "links": 1, "link": 3, "unlink": 2,
		"backup": 2, "backups": 1, "restore": 3, "restores": 2, "delete-backup": 2, "volumes": 2, "delete-volume": 3, "bucket": 1, "kept": 0, "delete-kept": 1}[verb]
	if verb == "backups" && len(args) == 2 {
		want = 2
	}
	if !ok {
		return bad
	}
	fs := newFlagSet("db " + verb)
	config := map[string]any{}
	limits := map[string]*int64{}
	var engine, version, services, fromBackup, confirm, service, property string
	var skipFinal, remove, previewCopy, keepCopy bool
	bucket := map[string]*string{}
	switch verb {
	case "create", "set":
		limits = map[string]*int64{"cpu-millis": fs.Int64("cpu-millis", 0, ""), "memory-mb": fs.Int64("memory-mb", 0, ""), "pids": fs.Int64("pids", 0, ""), "backups": fs.Int64("backups", 0, "")}
		fs.BoolVar(&previewCopy, "preview-copy", false, "")
		if verb == "create" {
			fs.StringVar(&engine, "engine", "", "")
			fs.StringVar(&version, "version", "", "")
			fs.StringVar(&services, "services", "", "")
			fs.StringVar(&fromBackup, "from-backup", "", "")
		}
	case "delete-kept":
		fs.StringVar(&confirm, "confirm", "", "")
		fs.BoolVar(&keepCopy, "keep-copy", false, "")
	case "delete", "restore", "delete-volume":
		fs.StringVar(&confirm, "confirm", "", "")
		if verb == "delete" {
			fs.BoolVar(&skipFinal, "skip-final-backup", false, "")
		}
	case "bucket":
		fs.BoolVar(&remove, "remove", false, "")
		for flag, field := range map[string]string{"endpoint": "endpoint", "region": "region", "bucket": "bucket", "prefix": "prefix", "access-key": "accessKey"} {
			bucket[field] = fs.String(flag, "", "")
		}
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
	fields := map[string]string{"cpu-millis": "cpuMillis", "memory-mb": "memoryMB", "pids": "pids", "backups": "backups"}
	fs.Visit(func(f *flag.Flag) { // only flags that were given: 0 is a value
		if v := limits[f.Name]; v != nil {
			config[fields[f.Name]] = *v
		}
		if f.Name == "preview-copy" {
			config["previewCopy"] = previewCopy
		}
	})
	switch verb { // backups of deleted projects, which have no project to name
	case "kept":
		return c.show("GET", "/api/backups", nil)
	case "delete-kept":
		if err := c.confirmName(pos[0], &confirm, "deletes backup "+pos[0]+" of a deleted project for good"); err != nil {
			return err
		}
		path := "/api/backups/" + esc(pos[0])
		if keepCopy {
			path += "?keepCopy=true"
		}
		return c.call("DELETE", path, nil, nil)
	}
	base := "/api/projects/" + esc(pos[0])
	links := base + "/services/" + esc(service) + "/links"
	switch verb {
	case "list":
		return c.show("GET", base+"/databases", nil)
	case "preview-servers":
		return c.show("GET", base+"/preview-servers", nil)
	case "create":
		if engine == "" {
			return bad
		}
		in := map[string]any{"name": pos[1], "engine": engine, "config": config}
		if version != "" {
			in["version"] = version
		}
		if fromBackup != "" {
			in["restoreFrom"] = fromBackup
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
		if err := c.confirmName(pos[1], &confirm, "deletes database "+pos[1]+" of "+pos[0]+" with its data"); err != nil {
			return err
		}
		path := base + "/databases/" + esc(pos[1]) + "?confirm=" + esc(confirm)
		if skipFinal {
			path += "&skipFinalBackup=true"
		}
		return c.call("DELETE", path, nil, nil)
	case "backup":
		return c.show("POST", base+"/databases/"+esc(pos[1])+"/backups", nil)
	case "backups":
		if len(pos) == 2 {
			return c.show("GET", base+"/databases/"+esc(pos[1])+"/backups", nil)
		}
		return c.show("GET", base+"/backups", nil)
	case "restore":
		if err := c.confirmName(pos[1], &confirm, "replaces everything in database "+pos[1]+" of "+pos[0]+" with backup "+pos[2]); err != nil {
			return err
		}
		if err := c.call("POST", base+"/databases/"+esc(pos[1])+"/restore", map[string]any{"backup": pos[2], "confirm": confirm}, nil); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(c.errOut, "restoring; hanrel db list %s shows how it went\n", pos[0])
		return nil
	case "restores":
		return c.show("GET", base+"/databases/"+esc(pos[1])+"/restores", nil)
	case "delete-backup":
		return c.call("DELETE", base+"/backups/"+esc(pos[1]), nil, nil)
	case "volumes":
		return c.show("GET", base+"/databases/"+esc(pos[1])+"/volumes", nil)
	case "delete-volume":
		if err := c.confirmName(pos[1], &confirm, "deletes volume "+pos[2]+" of database "+pos[1]+" of "+pos[0]+" with the data in it"); err != nil {
			return err
		}
		return c.call("DELETE", base+"/databases/"+esc(pos[1])+"/volumes/"+esc(pos[2]), nil, nil)
	case "bucket":
		return c.bucketCommand(base+"/backup-target", bucket, remove, bad)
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

// confirmName asks for a database's name on stdin unless --confirm gave it.
func (c *client) confirmName(name string, confirm *string, what string) error {
	if *confirm == "" {
		_, _ = fmt.Fprintf(c.errOut, "This %s.\nType %s to go on: ", what, name)
		_, _ = fmt.Fscanln(c.in, confirm) // no answer is a wrong answer
	}
	if *confirm != name {
		return fmt.Errorf("nothing done: %q was not confirmed", name)
	}
	return nil
}

// bucketCommand shows, removes or sets a project's backup bucket.
func (c *client) bucketCommand(path string, flags map[string]*string, remove bool, bad error) error {
	in, given := map[string]string{}, false
	for field, v := range flags {
		in[field] = *v
		given = given || *v != ""
	}
	switch {
	case remove && given:
		return bad
	case remove:
		return c.call("DELETE", path, nil, nil)
	case !given:
		return c.show("GET", path, nil)
	case in["endpoint"] == "" || in["region"] == "" || in["bucket"] == "" || in["accessKey"] == "":
		return bad
	}
	secret, err := io.ReadAll(io.LimitReader(c.in, 1<<10))
	if err != nil {
		return err
	}
	if in["secretKey"] = strings.TrimSpace(string(secret)); in["secretKey"] == "" {
		return fmt.Errorf("%w: give the secret key on stdin, so it stays out of argv and shell history", errUsage)
	}
	return c.call("PUT", path, in, nil)
}
