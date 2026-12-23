package deploy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

// The names inside a managed Postgres server: hanrel's own superuser, which
// can log in only from inside the container, and the app's role and database.
const (
	PostgresAdmin = "postgres"
	PostgresApp   = "app"
)

// NewPassword is a new random database password, sealed: 48 hex characters, so
// it needs no quoting in SQL, a URL or a config file.
func NewPassword(key []byte) ([]byte, error) {
	b := make([]byte, 24)
	rand.Read(b)
	return secrets.Seal(key, []byte(hex.EncodeToString(b)))
}

// Conn is how a service reaches a managed database: the one place that knows.
// The host resolves only on the project's own network, and the connection is
// plain TCP inside it.
type Conn struct {
	Engine, Host   string
	Port           int
	User, Password string
	Database       string // a Postgres database name, or a Redis logical database number
}

// ProductionConn is the address production services use for db.
func ProductionConn(key []byte, db store.Database) (Conn, error) {
	pw, err := secrets.Open(key, db.Password)
	if err != nil {
		return Conn{}, fmt.Errorf("password of database %s: %w", db.Name, err)
	}
	c := Conn{Engine: db.Engine, Host: db.Name, Port: 5432, User: PostgresApp, Password: string(pw), Database: PostgresApp}
	if db.Engine == store.Redis {
		c.Port, c.User, c.Database = 6379, "default", "0"
	}
	return c, nil
}

// URL is c as a connection string.
func (c Conn) URL() string {
	scheme := "postgresql"
	if c.Engine == store.Redis {
		scheme = "redis"
	}
	u := url.URL{Scheme: scheme, User: url.UserPassword(c.User, c.Password), Host: net.JoinHostPort(c.Host, strconv.Itoa(c.Port)), Path: "/" + c.Database}
	return u.String()
}

// Property returns the part of c one of store.LinkProperties names.
func (c Conn) Property(name string) (string, error) {
	switch name {
	case "url":
		return c.URL(), nil
	case "host":
		return c.Host, nil
	case "port":
		return strconv.Itoa(c.Port), nil
	case "user":
		return c.User, nil
	case "password":
		return c.Password, nil
	case "database":
		return c.Database, nil
	}
	return "", fmt.Errorf("unknown database property %q", name)
}

// addLinks puts the env vars of a service's database links into env, sealed.
// A key env has already keeps its value: setting it by hand overrides a link.
func (d *Deployer) addLinks(svc store.Service, env map[string][]byte) (public []string, err error) {
	links, err := d.Store.ServiceLinks(svc.ID)
	if err != nil {
		return nil, fmt.Errorf("read database links: %w", err)
	}
	return d.link(svc, links, env, func(db store.Database) (Conn, bool, error) {
		c, err := ProductionConn(d.Key, db)
		return c, true, err
	})
}

// Data runs managed databases, and gives previews their own. data.Manager is
// one.
type Data interface {
	// BringUp starts a project's databases that are in status creating.
	BringUp(projectID string) error
	// PreviewConn records what a preview gets for db, without touching any
	// server. A db without an ID is one only the preview's branch declares.
	PreviewConn(db store.Database, pv store.Preview, network string) (Conn, error)
	// ReadyPreview makes what was recorded run; has is whether there is any.
	ReadyPreview(ctx context.Context, pv store.Preview) (has bool, err error)
	// ResetPreview has the next ReadyPreview start over.
	ResetPreview(previewID string) error
	// DetachPreview frees a stopped preview's network, keeping its data.
	DetachPreview(ctx context.Context, previewID string) error
	// DropPreview removes everything.
	DropPreview(ctx context.Context, previewID string) error
}

// addPreviewLinks is addLinks for a preview: each link leads to what is the
// preview's own, never to production's. only, if not "", leaves out the links to
// databases of another engine. REDIS_PREFIX goes with a Redis, for apps written
// to share one; the preview has it to itself.
func (d *Deployer) addPreviewLinks(s slot, links []store.Link, only string, env map[string][]byte) (public []string, err error) {
	if d.Data == nil {
		return nil, nil
	}
	redis := false
	public, err = d.link(s.svc, links, env, func(db store.Database) (Conn, bool, error) {
		if only != "" && db.Engine != only {
			return Conn{}, false, nil
		}
		c, err := d.Data.PreviewConn(db, s.pv, s.network())
		redis = redis || db.Engine == store.Redis
		return c, true, err
	})
	if err != nil || !redis || env[redisPrefix] != nil {
		return public, err
	}
	env[redisPrefix], err = secrets.Seal(d.Key, []byte(s.pv.ID+":"))
	return append(public, redisPrefix), err
}

const redisPrefix = "REDIS_PREFIX"

// retireData detaches a stopped preview's databases, or drops a closed one's,
// and removes the network they kept in use. Its services have stopped, so no
// deploy connects them again, unless a push made the preview active meanwhile:
// then they stay.
func (d *Deployer) retireData(ctx context.Context, p store.Project, previewID string) error {
	if d.Data == nil {
		return nil
	}
	pv, err := d.Store.PreviewByID(previewID)
	if err != nil || pv.State == "active" {
		return err
	}
	if pv.State == "closed" {
		err = d.Data.DropPreview(ctx, pv.ID)
	} else {
		err = d.Data.DetachPreview(ctx, pv.ID)
	}
	return errors.Join(err, d.Runner.RemoveNetwork(ctx, PreviewNetwork(p, pv)))
}

const (
	seedTimeout = 15 * time.Minute
	seedSuffix  = "-seed" // of the container's name
)

// previewData makes the databases dep's preview needs before its service
// starts, and runs the service's seed command if it has not run there yet. A
// seed that fails fails the deploy, and the next one gets new databases.
func (d *Deployer) previewData(ctx context.Context, s slot, dep store.Deploy, vals [][]byte) error {
	if d.Data == nil || s.pv.ID == "" {
		return nil
	}
	defer d.keepAwake(ctx, s, false)() // a seed takes longer than an idle server stays up
	has, err := d.Data.ReadyPreview(ctx, s.pv)
	if err != nil {
		return err
	}
	// A fork without the preview env has no Postgres to seed.
	if !has || len(dep.Config.PreviewSeed) == 0 || (s.pv.Fork && !s.p.ForkPreviewEnv) {
		return nil
	}
	if done, err := d.Store.Seeded(s.pv.ID, s.svc.ID); err != nil || done {
		return err
	}
	f, err := os.OpenFile(BuildLogPath(d.DataDir, dep.ID), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600) //nolint:gosec // path is DataDir plus a store generated deploy ID
	if err != nil {
		return err
	}
	w := secrets.Redactor(&cappedWriter{w: f, left: maxBuildLog}, vals)
	_, _ = io.WriteString(w, "\nhanrel: running previewSeed\n") // the log is best effort; the exit code decides
	sctx, cancel := context.WithTimeout(ctx, seedTimeout)
	defer cancel()
	spec, err := d.spec(sctx, s, dep)
	exit := 0
	if err == nil {
		spec.Name += seedSuffix
		spec.Entrypoint, spec.Port, spec.Aliases, spec.Volume = dep.Config.PreviewSeed, 0, nil, nil
		exit, err = d.Runner.RunJob(sctx, spec, w)
	}
	err = errors.Join(err, w.Close(), f.Close())
	if err == nil && exit != 0 {
		err = fmt.Errorf("exit code %d, see the build log", exit)
	}
	if err != nil {
		return errors.Join(fmt.Errorf("previewSeed: %w", err), d.Data.ResetPreview(s.pv.ID))
	}
	return d.Store.SetSeeded(s.pv.ID, s.svc.ID)
}

// stopSeeds stops what is left of the seed commands of interrupted deploys.
func (d *Deployer) stopSeeds(ctx context.Context, stuck []store.Deploy) error {
	var errs []error
	for _, x := range stuck {
		if x.PreviewID == "" {
			continue
		}
		p, err := d.Store.ProjectByID(x.ProjectID)
		if err == nil {
			err = d.Runner.Stop(ctx, containerFor(p, x)+seedSuffix)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// link sets the env var of each link to its property of what
// conn returns, sealed, unless env has the key or conn says to skip it. public
// are the keys it set that hold no secret but a host, port, user or database
// name: redacting those would blank out words like "main" all over the logs.
func (d *Deployer) link(svc store.Service, links []store.Link, env map[string][]byte, conn func(store.Database) (Conn, bool, error)) (public []string, err error) {
	for _, l := range links {
		if _, ok := env[l.Key]; ok {
			continue
		}
		c, ok, err := conn(l.Database)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		v, err := c.Property(l.Property)
		if err != nil {
			return nil, err
		}
		if env[l.Key], err = secrets.Seal(d.Key, []byte(v)); err != nil {
			return nil, err
		}
		if l.Property != "url" && l.Property != "password" {
			public = append(public, l.Key)
		} else if c.Engine == store.Redis && l.Database.Name == svc.Config.NextCacheRedis && env[nextRedisKey] == nil {
			if env[nextRedisKey], err = secrets.Seal(d.Key, []byte(nextRedis(c, svc.ID))); err != nil {
				return nil, err
			}
		}
	}
	return public, nil
}

const (
	databaseWait = 3 * time.Minute
	databasePoll = 250 * time.Millisecond
)

// waitDatabases gives the databases a production service is linked to time to
// start: a hanrel.yaml can declare both in one push. It never fails a deploy:
// the service's own health check decides.
func (d *Deployer) waitDatabases(ctx context.Context, s slot) {
	if d.Data == nil || s.pv.ID != "" {
		return
	}
	for end := time.Now().Add(databaseWait); time.Now().Before(end); {
		links, err := d.Store.ServiceLinks(s.svc.ID)
		if err != nil || !slices.ContainsFunc(links, func(l store.Link) bool { return l.Database.Status == store.DBCreating }) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(databasePoll):
		}
	}
}

// urlPassword is the password inside a connection string, "" if v is not one.
// An app that logs its database settings prints the parts, not the whole URL.
func urlPassword(v string) string {
	u, err := url.Parse(v)
	if err != nil || u.User == nil {
		return ""
	}
	pw, _ := u.User.Password()
	return pw
}
