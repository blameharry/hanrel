package deploy

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"io"
)

// nextCache is the cache volume of the slot's service, mounted if it is a
// Next.js app hanrel built. A preview has its own, so nothing cached is ever
// shared between production and a preview, or between previews.
func (s slot) nextCache() string {
	if s.pv.ID == "" {
		return nextCachePrefix + s.svc.ID
	}
	return nextCachePrefix + s.svc.ID + "-" + s.pv.ID
}

const (
	diskPrefix      = "hanrel-disk-"
	nextCachePrefix = "hanrel-next-"
)

// actionKey is the AES-256 key Next.js encrypts server action arguments with,
// and salts action ids with: the same for every deploy of a service, so a page
// opened before a deploy still works after it, and another one in each preview.
func actionKey(key []byte, serviceID, previewID string) string {
	m := hmac.New(sha256.New, subkey(key, "hanrel next action key v1"))
	_, _ = io.WriteString(m, "hanrel-next-action-key\x00"+serviceID+"\x00"+previewID) // hash writes never fail
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

// nextRedisKey tells hanrel's cache handler in a Next.js image to keep entries
// in a Redis. It is set only when the service asks for it (NextCacheRedis) and
// is linked to that Redis with its password: the cache is no way to a database
// the service was not given. A value of the app's own wins.
const nextRedisKey = "HANREL_NEXT_REDIS"

// nextRedis is its value: the connection, with the service as the fragment,
// since the services of a project can share a Redis but no entries.
func nextRedis(c Conn, serviceID string) string { return c.URL() + "#" + serviceID }
