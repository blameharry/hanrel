package build

import (
	"strings"
	"testing"
)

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

// Branch previews share a build cache, and none may read another one's secrets
// there. Production keeps its draft mode keys from deploy to deploy.
func TestBranchesDoNotShareSecrets(t *testing.T) {
	for _, branches := range []bool{true, false} {
		b, err := renderDockerfile(Detected{Kind: KindNext, PM: PMNpm, Branches: branches}, "p_abc", nil)
		if err != nil {
			t.Fatal(err)
		}
		want := 0
		if branches {
			want = 2 // before and after the build
		}
		if n := strings.Count(string(b), ".next/cache/.previewinfo"); n != want {
			t.Errorf("branches %v: .previewinfo removed %d times, want %d", branches, n, want)
		}
		if n := strings.Count(string(b), ".next/cache/.rscinfo"); n != 2 {
			t.Errorf("branches %v: .rscinfo removed %d times, want 2", branches, n)
		}
	}
}
