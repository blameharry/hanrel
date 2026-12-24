package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
)

// An update that leaves no app answering has to go back. Which ones could be
// expected to answer, the version before it says when it stops, right before
// hanrel update copies the database. Nothing asks the apps in between.

// settingAnswered holds what answered was when hanrel last stopped. It is gone
// once hanrel runs, so that it is never of an older stop than the last.
const settingAnswered = "answered at stop"

type answered struct {
	Apps []deploy.App `json:"apps"`
	Boot string       `json:"boot"` // see bootID
	// Refused: a start of the version after found none of Apps up. hanrel update
	// goes back after the first such start. If there is another, nobody did, and
	// one that failed too would leave the box without its API for good.
	Refused bool `json:"refused,omitempty"`
}

// askTime is for all apps together, asked at once: each has 2 seconds.
const askTime = 5 * time.Second

// afterProduction is how the apps are looked at once production is back.
var afterProduction = deploy.Window{Every: 2 * time.Second, For: 24 * time.Second, Most: time.Minute} // shorter in tests

// bootID names this boot of the box, "" where there is no such name.
func bootID() string {
	b, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(b))
}

func (a answered) save(st *store.Store, key []byte) error {
	raw, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return st.SetSetting(key, settingAnswered, raw)
}

// recordAnswering keeps which awake apps answer now.
func recordAnswering(st *store.Store, key []byte, d *deploy.Deployer) error {
	apps, err := d.AwakeApps()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), askTime)
	defer cancel()
	yes, _ := d.Answering(ctx, apps)
	return answered{Apps: yes, Boot: bootID()}.save(st, key)
}

func dropAnswering(st *store.Store) {
	if err := st.DropSetting(settingAnswered); err != nil {
		slog.Warn("forget which apps answered at the last stop", "err", err)
	}
}

// appsAfterUpdate fails if there are apps that answered before the update and
// none of them is up now. It logs which are not, in a line that hanrel update
// shows too: it goes by "after the update".
func appsAfterUpdate(ctx context.Context, st *store.Store, key []byte, d *deploy.Deployer) error {
	var was answered
	raw, err := st.Setting(key, settingAnswered)
	none := errors.Is(err, store.ErrNotFound) // the version before kept none, or was killed
	if err == nil {
		err = json.Unmarshal(raw, &was)
	}
	if err != nil && !none { // no reason to refuse every start from here on
		slog.Warn("read which apps answered before the update", "err", err)
		none = true
	}
	rebooted := !none && was.Boot != bootID() // so an app can be down for that
	if none || rebooted {
		if was.Apps, err = d.AwakeApps(); err != nil {
			return fmt.Errorf("list the apps after the update: %w", err)
		}
	}
	if len(was.Apps) == 0 {
		return nil
	}
	w := afterProduction
	if none || rebooted || was.Refused {
		w.Most = w.For // nothing hangs on it
	}
	up, down := d.Steady(ctx, was.Apps, w)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case len(down) == 0:
	case none || rebooted:
		slog.Warn("after the update these apps do not answer, and whether they did before it is not known: " + appNames(down))
	case len(up) > 0:
		slog.Warn(fmt.Sprintf("after the update %d of the %d apps that answered before it do not: %s", len(down), len(was.Apps), appNames(down)))
	case was.Refused:
		slog.Error("after the update none of the apps that answered before it does, but nobody put the old version back, so hanrel goes on: " + appNames(down))
	default:
		was.Refused = true
		return errors.Join(fmt.Errorf("after the update none of the apps that answered before it does: %s", appNames(down)), was.save(st, key))
	}
	return nil
}

// appNames lists apps for a terminal; their names have been validated.
func appNames(apps []deploy.App) string {
	const most = 20
	var out []string
	for i, a := range apps {
		if i == most {
			out = append(out, fmt.Sprintf("and %d more", len(apps)-most))
			break
		}
		out = append(out, a.Name)
	}
	return strings.Join(out, ", ")
}
