package serve

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/blameharry/hanrel/internal/store"
)

// settingServer holds what serve last ran as.
const settingServer = "server"

// settingReady holds the version that was last ready.
const settingReady = "server ready"

// updating reports whether version starts for the first time after another one
// ran here, and has not been ready yet: hanrel update may still put the other one
// and its database back. Call it before auditServer.
func updating(st *store.Store, key []byte, version string) (bool, error) {
	was, err := st.Setting(key, settingReady)
	if err == nil {
		return string(was) != version, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return false, fmt.Errorf("read which version was ready: %w", err)
	}
	raw, err := st.Setting(key, settingServer) // a version from before settingReady
	if errors.Is(err, store.ErrNotFound) {
		return false, nil // the first start of all
	}
	ran := map[string]string{}
	if err == nil {
		err = json.Unmarshal(raw, &ran)
	}
	if err != nil {
		return false, fmt.Errorf("read what the server last ran as: %w", err)
	}
	// Kept, since auditServer overwrites it: this one may start twice before it
	// is ready.
	return ran["version"] != version, st.SetSetting(key, settingReady, []byte(ran["version"]))
}

// markReady keeps that version was ready. A restart of it writes nothing: a full
// disk must not stop one.
func markReady(st *store.Store, key []byte, version string) error {
	if was, err := st.Setting(key, settingReady); err == nil && string(was) == version {
		return nil
	}
	return st.SetSetting(key, settingReady, []byte(version))
}

// running is what of o a change of belongs in the audit log: the release, and
// what an admin decides on the box's own command line. None of it is a secret.
func (o Options) running() map[string]string {
	unknown := "" // not an entry when it is off, as nearly always
	if o.RemoveUnknown {
		unknown = "true"
	}
	return map[string]string{
		"remove-unknown-containers": unknown,
		"version":                   o.Version, "base-domain": o.BaseDomain, "preview-domain": o.PreviewDomain,
		"http": o.HTTPAddr, "https": o.HTTPSAddr, "api": o.APIAddr, "tls": strconv.FormatBool(o.TLS),
		"internal": strconv.FormatBool(o.Internal), "github-poll": strconv.FormatBool(o.GitHubPoll),
		"email": o.Email, "github-poll-interval": o.GitHubPollInterval.String(), "allow-rootful": strconv.FormatBool(o.AllowRootful), "preview-postgres-gb": strconv.FormatInt(o.PreviewPostgresGB, 10),
	}
}

// auditServer records, once, what changed about this server since serve last
// ran: an update by hanrel update or by hand (server:update), and other flags
// (server:settings). Nobody signs in to hanrel for either, so the actor is
// local: whoever is an admin of the box. The first start is an entry too.
func auditServer(st *store.Store, key []byte, now map[string]string) error {
	was := map[string]string{}
	raw, err := st.Setting(key, settingServer)
	first := errors.Is(err, store.ErrNotFound)
	if err == nil {
		err = json.Unmarshal(raw, &was)
	}
	if err != nil && !first {
		return fmt.Errorf("read what the server last ran as: %w", err)
	}
	var updated, set []string
	for _, k := range slices.Sorted(maps.Keys(now)) {
		switch {
		case !first && was[k] == now[k]:
		case k == "version":
			updated = append(updated, fmt.Sprintf("version=%q previous=%q", now[k], was[k]))
		case first && now[k] == "":
		default:
			set = append(set, fmt.Sprintf("%s=%q", k, now[k]))
		}
	}
	for action, what := range map[string][]string{"server:update": updated, "server:settings": set} {
		if len(what) == 0 {
			continue
		}
		if err := st.Audit(store.AuditEntry{TeamID: store.DefaultTeam, Actor: "local", Action: action, Target: strings.Join(what, " "), IP: "local"}); err != nil {
			return err
		}
	}
	if len(updated)+len(set) == 0 {
		return nil
	}
	if raw, err = json.Marshal(now); err != nil {
		return err
	}
	return st.SetSetting(key, settingServer, raw) // after the entries: a crash between writes them twice, never not at all
}
