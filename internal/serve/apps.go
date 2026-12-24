package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
)

// An update that leaves no app answering has to go back. Which ones could be
// expected to answer, the version before it says when it stops, right before
// hanrel update copies the database. Nothing asks the apps in between.

// settingAnswered holds the apps that answered when hanrel last stopped. It is
// gone once hanrel runs, so that it is never of an older stop than the last.
const settingAnswered = "answered at stop"

// askTime is for all apps together, asked at once: each has 2 seconds.
const askTime = 5 * time.Second

// appsStay is how long after production is back the apps are asked: one that
// answers once and dies is not up.
var appsStay = 5 * time.Second // shorter in tests

// recordAnswering keeps which awake apps answer now.
func recordAnswering(st *store.Store, key []byte, d *deploy.Deployer) error {
	apps, err := d.AwakeApps()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), askTime)
	defer cancel()
	yes, _ := d.Answering(ctx, apps)
	raw, err := json.Marshal(append([]deploy.App{}, yes...))
	if err != nil {
		return err
	}
	return st.SetSetting(key, settingAnswered, raw)
}

// appsAfterUpdate fails if there are apps that answered before the update and
// none of them does now. It logs which do not, in a line that hanrel update
// shows too: it goes by "after the update".
func appsAfterUpdate(ctx context.Context, st *store.Store, key []byte, d *deploy.Deployer) error {
	raw, err := st.Setting(key, settingAnswered)
	known := err == nil
	var before []deploy.App
	switch {
	case known:
		err = json.Unmarshal(raw, &before)
	case errors.Is(err, store.ErrNotFound): // the version before kept none, or was killed
		before, err = d.AwakeApps()
	}
	if err != nil {
		return fmt.Errorf("read which apps answered before the update: %w", err)
	}
	if len(before) == 0 {
		return nil
	}
	select {
	case <-time.After(appsStay):
	case <-ctx.Done():
	}
	_, no := d.Answering(ctx, before)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case len(no) == 0:
		return nil
	case !known:
		slog.Warn("after the update these apps do not answer, and whether they did before it is not known: " + appNames(no))
		return nil
	case len(no) < len(before):
		slog.Warn(fmt.Sprintf("after the update %d of the %d apps that answered before it do not: %s", len(no), len(before), appNames(no)))
		return nil
	}
	return fmt.Errorf("after the update none of the apps that answered before it does: %s", appNames(no))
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
