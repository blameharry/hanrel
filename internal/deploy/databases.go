package deploy

import (
	"fmt"
	"net"
	"net/url"
	"strconv"

	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

// The names inside a managed Postgres server: hanrel's own superuser, which
// can log in only from inside the container, and the app's role and database.
const (
	PostgresAdmin = "postgres"
	PostgresApp   = "app"
)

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
func (d *Deployer) addLinks(serviceID string, env map[string][]byte) error {
	links, err := d.Store.ServiceLinks(serviceID)
	if err != nil {
		return fmt.Errorf("read database links: %w", err)
	}
	for _, l := range links {
		if _, ok := env[l.Key]; ok {
			continue
		}
		c, err := ProductionConn(d.Key, l.Database)
		if err != nil {
			return err
		}
		v, err := c.Property(l.Property)
		if err != nil {
			return err
		}
		if env[l.Key], err = secrets.Seal(d.Key, []byte(v)); err != nil {
			return err
		}
	}
	return nil
}

// dropPublic removes from dep's opened env what a database link put there that
// is no secret: a host, port, user or database name. Redacting those would
// blank out words like "main" and "5432" all over the logs.
func (d *Deployer) dropPublic(dep store.Deploy, env map[string]string) error {
	links, err := d.Store.ServiceLinks(dep.ServiceID)
	if err != nil {
		return fmt.Errorf("read database links: %w", err)
	}
	for _, l := range links {
		if l.Property == "url" || l.Property == "password" {
			continue
		}
		c, err := ProductionConn(d.Key, l.Database)
		if err != nil {
			return err
		}
		if v, err := c.Property(l.Property); err == nil && env[l.Key] == v {
			delete(env, l.Key)
		}
	}
	return nil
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
