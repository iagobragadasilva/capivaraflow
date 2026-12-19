package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"capivaraflow/internal/app"
	"capivaraflow/internal/ctl"
	"capivaraflow/internal/update"
)

// selfUpdate is what capi self-update needs from the machine; tests replace
// its parts.
type selfUpdate struct {
	client     func() *update.Client
	executable func() (string, error)
	machine    func() update.Machine
	current    string
}

// errServerMachine is the refusal on a machine that runs a server.
var errServerMachine = errors.New("This machine is a server: use capi admin update (backs up and restarts safely).")

// selfUpdateCmd replaces this machine's capi with another release. It
// talks to no capivaraflow server, only to the releases on GitHub.
func (c *cli) selfUpdateCmd() *cobra.Command {
	su := &selfUpdate{
		client: func() *update.Client {
			cfg := c.config()
			return &update.Client{Repository: cfg.UpdateRepository, API: cfg.UpdateAPIURL, Download: cfg.UpdateDownloadURL}
		},
		executable: func() (string, error) {
			self, err := os.Executable()
			if err != nil {
				return "", err
			}
			return filepath.EvalSymlinks(self)
		},
		machine: update.ThisMachine,
		current: app.Version,
	}
	return su.command()
}

func (su *selfUpdate) command() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "self-update [VERSION]",
		Short: "Update only this machine's capi file to the latest or a chosen release (no server is touched)",
		Long: `Updates only THIS MACHINE's capi file: it downloads the release from GitHub,
checks its SHA-256, checks that it runs, and replaces the running executable,
keeping the old one beside it as .previous. It talks to no capivaraflow server;
to update a server, use "capi admin update".

On a machine that runs a capivaraflow server it refuses: there, the binary is
the server, and "capi admin update" backs up and restarts it safely.

If the file is not writable by you (installed as root), run it with sudo, or
reinstall with deploy/install.sh.`,
		Example: `  capi self-update
  capi self-update v0.1.29
  capi self-update list`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			version := ""
			if len(args) == 1 {
				version = args[0]
			}
			return su.run(cmd.Context(), version)
		},
	}
	var output string
	var all bool
	list := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List the releases this machine's capi can be updated to (newer ones marked)",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
			defer cancel()
			releases, err := su.client().Releases(ctx)
			if err != nil {
				return err
			}
			if output != "json" && output != "yaml" {
				fmt.Fprintf(os.Stderr, "Releases for this machine's capi, which is %s:\n", su.current)
			}
			return ctl.ListReleases(output, ctl.ReleaseRows(releases, su.current), all)
		},
	}
	list.Flags().StringVarP(&output, "output", "o", "table", "table, json or yaml")
	list.Flags().BoolVar(&all, "all", false, "list every release, not only the newer ones, the installed one and the "+fmt.Sprint(ctl.OlderShown)+" before it")
	cmd.AddCommand(list)
	return cmd
}

func (su *selfUpdate) run(ctx context.Context, version string) error {
	if server, why := su.machine().IsServer(); server {
		return fmt.Errorf("%w\n(%s)", errServerMachine, why)
	}
	target, err := su.executable()
	if err != nil {
		return err
	}
	if err := writable(target); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	client := su.client()
	if version == "" {
		latest, err := client.Latest(ctx)
		if err != nil {
			return err
		}
		version = latest.Version
		if !update.Valid(su.current) {
			return fmt.Errorf("this capi is a development build (%s); name the release to install: capi self-update %s", su.current, version)
		}
		if update.Compare(version, su.current) <= 0 {
			fmt.Printf("This machine's capi is %s; the latest release is %s. Nothing to do.\n", su.current, version)
			return nil
		}
	} else {
		if !strings.HasPrefix(version, "v") {
			version = "v" + version
		}
		if !update.Valid(version) {
			return fmt.Errorf("%q is not a release version (see capi self-update list)", version)
		}
		if update.Valid(su.current) && update.Compare(version, su.current) == 0 {
			fmt.Printf("This machine's capi is already %s.\n", version)
			return nil
		}
	}
	fmt.Printf("This machine's capi (%s): %s → %s\n", target, su.current, version)
	show := newUpdateProgress()
	client.Progress = show.on
	if err := client.Install(ctx, version, target); err != nil {
		show.fail()
		if errors.Is(err, fs.ErrPermission) {
			return notWritable(target)
		}
		return err
	}
	show.done()
	fmt.Printf("This machine's capi is now %s (the previous one is kept as %s.previous).\n", version, target)
	fmt.Println("A server you started from this file keeps the old version until you start it again.")
	return nil
}

// writable checks that the executable and its folder can be replaced by
// this user, before anything is downloaded. It never asks for more rights.
func writable(target string) error {
	f, err := os.CreateTemp(filepath.Dir(target), ".capi-write-check-*")
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return notWritable(target)
		}
		return err
	}
	name := f.Name()
	f.Close()
	os.Remove(name)
	return nil
}

func notWritable(target string) error {
	return fmt.Errorf("cannot replace %s: its folder is not writable by you. Run: sudo capi self-update, or reinstall with deploy/install.sh", target)
}
