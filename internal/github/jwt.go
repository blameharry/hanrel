// Package github is a small stdlib client for the GitHub App REST calls hanrel
// needs. Tokens and keys never appear in errors or logs.
package github

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// App identifies a GitHub App and holds its signing key.
type App struct {
	ID       int64
	ClientID string
	Key      *rsa.PrivateKey
}

// ParseKey parses a PEM RSA private key: PKCS#1 (what GitHub issues) with a
// PKCS#8 fallback. Keys under 2048 bits and non RSA keys are refused.
func ParseKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("github: private key is not PEM")
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		k8, err8 := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err8 != nil {
			return nil, errors.New("github: private key is neither PKCS#1 nor PKCS#8")
		}
		var ok bool
		if key, ok = k8.(*rsa.PrivateKey); !ok {
			return nil, errors.New("github: private key is not RSA")
		}
	}
	if n := key.N.BitLen(); n < 2048 {
		return nil, fmt.Errorf("github: RSA key has %d bits, need at least 2048", n)
	}
	return key, nil
}

// JWT returns an RS256 App JWT: iat one minute back for clock drift, exp nine
// minutes ahead (GitHub allows ten), iss the client id or else the app id.
// Composed from crypto/rsa PKCS#1 v1.5 and SHA-256; no custom crypto.
func (a App) JWT(now time.Time) (string, error) {
	if a.Key == nil {
		return "", errors.New("github: app has no private key")
	}
	iss := a.ClientID
	if iss == "" {
		iss = strconv.FormatInt(a.ID, 10)
	}
	claims, err := json.Marshal(struct {
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
		Iss string `json:"iss"`
	}{now.Unix() - 60, now.Unix() + 540, iss})
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	signed := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, a.Key, crypto.SHA256, sum[:])
	if err != nil {
		return "", errors.New("github: signing the app JWT failed")
	}
	return signed + "." + enc.EncodeToString(sig), nil
}
