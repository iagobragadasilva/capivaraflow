package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/crypto/acme/autocert"

	"capivaraflow/internal/crypto"
	"capivaraflow/internal/routing"
)

// acmeVaultScope is the vault scope of the certificate cache: its own data
// key, apart from every workspace's.
const acmeVaultScope = "system:acme"

// vaultCache keeps autocert's files (the CA account key, certificates with
// their private keys, challenge tokens) in data_dir/acme, sealed by the vault.
// A copy of the data directory (a backup, a stolen disk) then holds no usable
// private key without the master key, like every other secret capivaraflow keeps.
type vaultCache struct {
	dir   autocert.DirCache // files 0600 in a 0700 folder
	vault *crypto.Vault
}

func (c vaultCache) Get(ctx context.Context, name string) ([]byte, error) {
	data, err := c.dir.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	plain, err := c.vault.Decrypt(ctx, acmeVaultScope, data)
	if err != nil {
		// An unreadable entry is requested again rather than stopping HTTPS.
		return nil, autocert.ErrCacheMiss
	}
	return plain, nil
}

func (c vaultCache) Put(ctx context.Context, name string, data []byte) error {
	sealed, err := c.vault.Encrypt(ctx, acmeVaultScope, data)
	if err != nil {
		return err
	}
	return c.dir.Put(ctx, name, sealed)
}

func (c vaultCache) Delete(ctx context.Context, name string) error { return c.dir.Delete(ctx, name) }

// setupRouteTLS configures the router for the public listeners and returns
// the ACME manager (nil when automatic HTTPS is off).
func (a *App) setupRouteTLS(ctx context.Context, certs *certReloader) *routing.Certs {
	a.DNSCert = a.setupDNSCert(ctx)
	opts := routing.TLSOptions{UIHost: a.Cfg.PublicHost, HTTPS: a.Cfg.HTTPSAddr != "", Private: a.DNSCert}
	if _, port, err := net.SplitHostPort(a.Cfg.HTTPSAddr); err == nil {
		opts.HTTPSPort = port
	}
	if certs != nil {
		opts.Manual = certs.get
	}
	if a.Cfg.ACMEEnabled {
		opts.ACME = routing.NewCerts(routing.ACMEConfig{
			Email:     a.Cfg.ACMEEmail,
			Directory: a.Cfg.ACMEDirectory,
			Cache:     vaultCache{dir: autocert.DirCache(filepath.Join(a.Cfg.DataDir, "acme")), vault: a.Vault},
			Log:       a.Log,
		})
	}
	a.Routes.SetTLS(opts)
	return opts.ACME
}

// publicServers starts the public listeners for routes (http_addr and
// https_addr). They are bound here so a port capivaraflow may not use stops the
// start with a clear message instead of failing in the background.
func (a *App) publicServers(handler http.Handler) ([]*http.Server, error) {
	var out []*http.Server
	start := func(addr string, h http.Handler, tlsCfg *tls.Config) error {
		srv, err := a.listenPublic(addr, h, tlsCfg)
		if err == nil {
			out = append(out, srv)
		}
		return err
	}
	if a.Cfg.HTTPSAddr != "" {
		if err := start(a.Cfg.HTTPSAddr, a.Routes.PublicHTTPS(handler), a.Routes.PublicTLSConfig()); err != nil {
			return out, err
		}
	}
	if a.Cfg.HTTPAddr != "" {
		if err := start(a.Cfg.HTTPAddr, a.Routes.PublicHTTP(handler), nil); err != nil {
			for _, s := range out {
				_ = s.Close()
			}
			return nil, err
		}
	}
	return out, nil
}

// listenError explains a refused public port: below 1024 the service needs a
// permission (CAP_NET_BIND_SERVICE) that it gets only from the installer's
// --public-ports, so the message names that command.
func listenError(addr string, err error) error {
	if errors.Is(err, syscall.EACCES) {
		return fmt.Errorf("listen on %s: %w (ports below 1024 need a permission this service lacks; grant it with: sudo capi local install --public-ports)", addr, err)
	}
	return fmt.Errorf("listen on %s: %w", addr, err)
}

// listenPublic binds addr and serves h on it, over TLS with tlsCfg.
func (a *App) listenPublic(addr string, h http.Handler, tlsCfg *tls.Config) (*http.Server, error) {
	ln, err := listen(addr)
	if err != nil {
		return nil, listenError(addr, err)
	}
	srv := &http.Server{Handler: h, TLSConfig: tlsCfg, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
	scheme := "http://"
	if tlsCfg != nil {
		scheme = "https://"
	}
	a.Log.Info("public listener for routes", "url", scheme+ln.Addr().String())
	go func() {
		var err error
		if tlsCfg != nil {
			err = srv.ServeTLS(ln, "", "")
		} else {
			err = srv.Serve(ln)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			a.Log.Error("public listener stopped", "addr", addr, "error", err)
		}
	}()
	return srv, nil
}
