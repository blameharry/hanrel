package deploy

import (
	"context"
	"encoding/base64"
	"slices"
	"testing"

	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

// The action key stays the same from deploy to deploy, and is another one in
// every preview and service.
func TestActionKeyPerSlot(t *testing.T) {
	e := setup(t)
	deployOK(t, e)
	deployOK(t, e)
	a := previewOK(t, e, PreviewDeploy{Preview: store.Preview{Branch: "a"}, SHA: sha("a")})
	previewOK(t, e, PreviewDeploy{Preview: store.Preview{Branch: "b"}, SHA: sha("b")})
	var keys []string
	for _, r := range e.b.Requests() {
		if raw, err := base64.StdEncoding.DecodeString(r.ActionKey); err != nil || len(raw) != 32 {
			t.Fatalf("action key %q: %d bytes, %v", r.ActionKey, len(raw), err)
		}
		keys = append(keys, r.ActionKey)
	}
	if keys[0] != keys[1] {
		t.Error("the key changed between two deploys")
	}
	keys = append(keys, actionKey(e.d.Key, "s_other", ""), actionKey(e.d.Key, a.ServiceID, a.PreviewID+"x"), actionKey(make([]byte, 31), a.ServiceID, ""))
	slices.Sort(keys)
	if n := len(slices.Compact(keys)); n != 6 {
		t.Errorf("%d different keys, want 6", n)
	}
}

// Every container of a slot gets the slot's cache volume and no other. A
// preview's goes when it closes, a service's when it is deleted.
func TestNextCacheVolume(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	deployOK(t, e)
	deployOK(t, e)
	pv := previewOK(t, e, PreviewDeploy{Preview: store.Preview{Branch: "a"}, SHA: sha("a")})
	previewOK(t, e, PreviewDeploy{Preview: store.Preview{Branch: "b"}, SHA: sha("b")})
	s := e.r.Specs()
	prod, a, b := s[0].CacheVolume, s[2].CacheVolume, s[3].CacheVolume
	if prod == "" || s[1].CacheVolume != prod || a == prod || b == prod || a == b {
		t.Fatalf("cache volumes: %q %q %q %q", prod, s[1].CacheVolume, a, b)
	}
	if err := e.d.TeardownPreview(ctx, pv.PreviewID); err != nil {
		t.Fatal(err)
	}
	if left, _ := e.r.Volumes(ctx); slices.Contains(left, a) || !slices.Contains(left, b) || !slices.Contains(left, prod) {
		t.Fatalf("after closing preview a: %v", left)
	}

	svc, err := e.d.Store.CreateService(store.Service{ProjectID: e.p.ID, Name: "site", Type: store.TypeWeb})
	if err != nil {
		t.Fatal(err)
	}
	dep, err := e.d.PrepareService(svc, "main")
	if err == nil {
		_, err = e.d.Execute(ctx, dep)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := e.d.DeleteService(ctx, svc, false); err != nil {
		t.Fatalf("a cache is not a disk, its loss needs no confirmation: %v", err)
	}
	if left, _ := e.r.Volumes(ctx); slices.Contains(left, nextCachePrefix+svc.ID) {
		t.Fatalf("after deleting the service: %v", left)
	}
}

// Only a service with a Redis' password gets it for its cache, and the app's own
// value wins.
func TestNextRedisNeedsTheLink(t *testing.T) {
	e := setup(t)
	d := e.d
	_, made, err := d.Store.CreateToken(store.Token{TeamID: e.p.TeamID})
	if err != nil {
		t.Fatal(err)
	}
	tok := store.Actor{TokenID: made.ID, TeamID: made.TeamID}
	sealed, err := secrets.Seal(d.Key, []byte("00112233445566778899aabbccddeeff"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := d.Store.CreateDatabase(tok, store.Database{ProjectID: e.p.ID, Name: "cache", Engine: store.Redis, Version: "8", Password: sealed}, nil)
	if err != nil {
		t.Fatal(err)
	}
	web, _ := d.Store.PrimaryService(e.p.ID)
	env := func() string {
		t.Helper()
		deployOK(t, e)
		specs := e.r.Specs()
		return specs[len(specs)-1].Env[nextRedisKey]
	}
	if got := env(); got != "" {
		t.Errorf("not linked: %q", got)
	}
	if err := d.Store.SetLink(tok, web, db, "CACHE_HOST", "host"); err != nil {
		t.Fatal(err)
	}
	if got := env(); got != "" {
		t.Errorf("linked without the password: %q", got)
	}
	if err := d.Store.SetLink(tok, web, db, "REDIS_URL", "url"); err != nil {
		t.Fatal(err)
	}
	if got := env(); got == "" {
		t.Error("linked, but the cache has no Redis")
	}
	e.setEnv(t, nextRedisKey, "off")
	if got := env(); got != "off" {
		t.Errorf("the app's own value gave way to %q", got)
	}
}
