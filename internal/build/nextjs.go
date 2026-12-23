package build

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
)

// actionKeyEnv is where Next.js reads the key of its server actions.
const actionKeyEnv = "NEXT_SERVER_ACTIONS_ENCRYPTION_KEY"

// withActionKey returns r with ActionKey in its env, unless the app has one of
// its own. BuildKit leaves secrets out of cache keys, so the key goes into the
// secrets hash: a preview never reuses the build of another one, key included.
func (r Request) withActionKey() Request {
	if r.ActionKey == "" || r.Env[actionKeyEnv] != "" {
		return r
	}
	env := map[string]string{actionKeyEnv: r.ActionKey}
	maps.Copy(env, r.Env)
	env[actionKeyEnv] = r.ActionKey // over an empty value
	sum := sha256.Sum256([]byte(r.SecretsHash + "\x00" + r.ActionKey))
	r.Env, r.SecretsHash = env, hex.EncodeToString(sum[:])
	return r
}
