package proxy

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/caddyserver/certmagic"
)

// Reachable reports whether the public internet reaches this machine on port
// 443 under host. It asks an ACME CA (ca "" is Let's Encrypt's staging
// directory, whose certificates nobody trusts) for a certificate by
// TLS-ALPN-01: the CA must connect to host:443 and be answered by this
// process. That is the path GitHub webhooks take, and no other service
// learns about the machine. The account and certificate are thrown away.
// It returns nil when reachable, otherwise why not. Nothing else may listen
// on 443 meanwhile.
func Reachable(ctx context.Context, host, email, ca string) error {
	if ca == "" {
		ca = certmagic.LetsEncryptStagingCA
	}
	dir, err := os.MkdirTemp("", "hanrel-detect-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }() // throwaway keys
	var cfg *certmagic.Config
	cache := certmagic.NewCache(certmagic.CacheOptions{GetConfigForCert: func(certmagic.Certificate) (*certmagic.Config, error) { return cfg, nil }})
	defer cache.Stop()
	cfg = certmagic.New(cache, certmagic.Config{Storage: &certmagic.FileStorage{Path: dir}})
	cfg.Issuers = []certmagic.Issuer{certmagic.NewACMEIssuer(cfg, certmagic.ACMEIssuer{CA: ca, TestCA: ca, Email: email, Agreed: true, DisableHTTPChallenge: true})}
	if err := cfg.ObtainCertSync(ctx, host); err != nil {
		if ctx.Err() != nil {
			err = errors.Join(ctx.Err(), err)
		}
		return fmt.Errorf("%s:443 did not pass an outside check: %w", host, err)
	}
	return nil
}
