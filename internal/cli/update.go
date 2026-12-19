package cli

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"capivaraflow/internal/app"
	"capivaraflow/internal/config"
	"capivaraflow/internal/update"
)

// updateCmd checks for and installs capivaraflow releases. As root under systemd it
// is also the updater the web app asks for a new version (--request).
func (c *cli) updateCmd() *cobra.Command {
	var install, request, restart, health string
	cmd := &cobra.Command{
		Use:   "update",
		Short: "Recovery: install a release on this machine's binary while the server is down",
		Long: "Acts on THIS machine's binary, not through a context: to update a running server, use\n" +
			"\"capi admin update\" (it backs up and restarts safely). This is for recovery, and for the\n" +
			"capivaraflow-update service.\n\n" +
			"Without flags, prints the installed and the latest release.\n" +
			"--install VERSION (or \"latest\") replaces this binary with that release, after checking its SHA-256.\n" +
			"--request FILE installs the version an administrator approved in the web app (used by the\n" +
			"capivaraflow-update systemd unit); it only accepts a release newer than this one.\n" +
			"With --restart UNIT the service is restarted and asked for its health: when the new version\n" +
			"does not answer in time, the previous binary is put back and the service restarted again.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Minute)
			defer cancel()
			cfg := c.config()
			client := &update.Client{Repository: cfg.UpdateRepository, API: cfg.UpdateAPIURL, Download: cfg.UpdateDownloadURL}
			show := newUpdateProgress()
			client.Progress = show.on
			self, err := os.Executable()
			if err != nil {
				return err
			}
			if self, err = filepath.EvalSymlinks(self); err != nil {
				return err
			}
			switch {
			case request != "":
				v, err := update.ApplyRequest(ctx, client, request, app.Version, self)
				if err != nil {
					show.fail()
				} else {
					show.done()
				}
				if v == "" && err == nil {
					fmt.Println("no update was requested")
					return nil
				}
				res := update.Result{Version: v, From: app.Version, At: time.Now()}
				if err == nil {
					fmt.Printf("installed %s (was %s)\n", v, app.Version)
					err = c.settle(ctx, cfg, self, v, restart, health, &res, show)
				}
				res.OK = err == nil
				if err != nil {
					res.Error = err.Error()
				}
				if v != "" {
					if werr := update.WriteResult(request, res); werr != nil {
						fmt.Fprintln(os.Stderr, "could not record the result:", werr)
					}
				}
				return err
			case install != "":
				v := install
				if v == "latest" {
					show.step("Looking for the latest release")
					r, err := client.Latest(ctx)
					if err != nil {
						show.fail()
						return err
					}
					show.done()
					v = r.Version
				}
				if update.Valid(app.Version) && update.Compare(v, app.Version) == 0 {
					fmt.Printf("%s is already installed\n", v)
					return nil
				}
				fmt.Printf("Updating %s to %s\n", app.Version, v)
				if err := client.Install(ctx, v, self); err != nil {
					show.fail()
					return err
				}
				show.done()
				fmt.Printf("installed %s at %s (was %s)\n", v, self, app.Version)
				return c.settle(ctx, cfg, self, v, restart, health, &update.Result{}, show)
			}
			r, err := client.Latest(ctx)
			if err != nil {
				return err
			}
			fmt.Printf("installed: %s\nlatest:    %s (%s)\n", app.Version, r.Version, r.URL)
			if update.Valid(app.Version) && update.Compare(r.Version, app.Version) > 0 {
				fmt.Println("A new release is available: capi local recover --install latest")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&install, "install", "", `release to install ("latest" or a version such as v1.2.0)`)
	cmd.Flags().StringVar(&request, "request", "", "install the version written in this file by the web app")
	cmd.Flags().StringVar(&health, "health", "", "address asked after the restart to see the new version running (default: this server's /api/v1/health)")
	cmd.Flags().StringVar(&restart, "restart", "", "systemd unit to restart after installing (e.g. capivaraflow.service)")
	return cmd
}

func restartUnit(ctx context.Context, unit string) error {
	if unit == "" {
		fmt.Println("A server already running from this binary keeps the old version until it is restarted.")
		return nil
	}
	out, err := exec.CommandContext(ctx, "systemctl", "restart", unit).CombinedOutput()
	if err != nil {
		return errors.New("restart " + unit + ": " + string(out))
	}
	return nil
}

// settle restarts the service on the new binary and makes sure it came up;
// if it did not, the binary that was replaced goes back and runs again.
func (c *cli) settle(ctx context.Context, cfg *config.Config, self, version, unit, health string, res *update.Result, show *updateProgress) error {
	if unit == "" {
		return restartUnit(ctx, unit)
	}
	if health == "" {
		host := cfg.Address
		if host == "" || host == "0.0.0.0" || host == "::" {
			host = "127.0.0.1"
		}
		scheme := "http"
		if cfg.TLSCertFile != "" {
			scheme = "https"
		}
		health = scheme + "://" + net.JoinHostPort(host, cfg.Port) + "/api/v1/health"
	}
	show.step("Restarting %s", unit)
	err := restartUnit(ctx, unit)
	if err == nil {
		show.step("Waiting for %s to answer", version)
		// asked on this machine: the certificate is for the public name
		client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
		err = update.WaitHealthy(ctx, client, health, version, 2*time.Minute)
	}
	if err == nil {
		show.done()
		return nil
	}
	show.fail()
	fmt.Fprintln(os.Stderr, err)
	show.step("Putting the previous version back")
	if rerr := update.Rollback(self); rerr != nil {
		show.fail()
		return fmt.Errorf("%w; and the previous version could not be put back: %v", err, rerr)
	}
	show.done()
	res.RolledBack = true
	if rerr := restartUnit(ctx, unit); rerr != nil {
		return fmt.Errorf("%w; the previous version was put back but did not restart: %v", err, rerr)
	}
	return fmt.Errorf("%w; the previous version is running again", err)
}
