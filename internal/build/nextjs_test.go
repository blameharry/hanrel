package build

import "testing"

func TestActionKeyReachesTheBuildAndItsCacheKey(t *testing.T) {
	r := Request{SecretsHash: "ab", ActionKey: "k1", Env: map[string]string{"A": "1"}}
	got := r.withActionKey()
	if got.Env[actionKeyEnv] != "k1" || got.Env["A"] != "1" || len(r.Env) != 1 {
		t.Fatalf("env = %v, request's own = %v", got.Env, r.Env)
	}
	if !hexRe.MatchString(got.SecretsHash) || got.SecretsHash == "ab" {
		t.Fatalf("secrets hash = %q", got.SecretsHash)
	}
	r.ActionKey = "k2"
	if other := r.withActionKey(); other.SecretsHash == got.SecretsHash {
		t.Fatal("two keys, one cache key: a preview could reuse another one's build")
	}
	r.Env[actionKeyEnv] = "own"
	if own := r.withActionKey(); own.Env[actionKeyEnv] != "own" || own.SecretsHash != "ab" {
		t.Fatalf("the app's own key was replaced: %v", own)
	}
}
