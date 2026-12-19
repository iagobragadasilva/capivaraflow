package ctl

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"capivaraflow/internal/update"
)

// updateStatus is what GET /update answers.
type updateStatus struct {
	Current  string `json:"current"`
	Disabled bool   `json:"disabled"`
	Latest   *struct {
		Version string `json:"version"`
		URL     string `json:"url"`
	} `json:"latest"`
	Available bool   `json:"available"`
	CanApply  bool   `json:"canApply"`
	Error     string `json:"error"`
	Pending   string `json:"pending"`
	Last      *struct {
		Version    string    `json:"version"`
		OK         bool      `json:"ok"`
		Error      string    `json:"error"`
		RolledBack bool      `json:"rolledBack"`
		At         time.Time `json:"at"`
	} `json:"last"`
}

// serverUpdateCmd is the older "capi admin update [--install]", kept hidden
// for scripts: it acts like capi admin update, without asking.
func serverUpdateCmd() *cobra.Command {
	var install, now bool
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "update",
		Short: "Check the server's version, or update the server to the latest release",
		Long: `Shows the release the server runs and the latest one. With --install the
server makes a backup, installs the latest release (checked by its SHA-256)
and restarts; the command waits until the new version answers, and says so
when the server put the previous one back.

This is about the server signed in to. "capi local recover" updates the capi binary
on this machine. It needs an instance administrator's API key that is not
read-only, and a server installed as a service.`,
		Example: `  capi admin update
  capi admin update --install`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			var st updateStatus
			if err := c.Do(ctx, "GET", "/update?refresh=1", nil, &st); err != nil {
				return err
			}
			if st.Disabled {
				return errors.New("update checks are turned off on this server")
			}
			latest := "unknown"
			if st.Latest != nil {
				latest = st.Latest.Version
			}
			fmt.Printf("server:    %s\ninstalled: %s\nlatest:    %s\n", c.Server, st.Current, latest)
			if st.Error != "" {
				fmt.Println("the server could not look for releases:", st.Error)
			}
			if !st.Available || st.Latest == nil {
				if st.Error == "" {
					fmt.Println("The server is up to date.")
				}
				return nil
			}
			if !install {
				fmt.Println("A new release is available: capi admin update")
				return nil
			}
			if !st.CanApply {
				return errors.New("this server cannot update itself (it is not installed as a service); update it on the machine with: sudo capi local recover --install latest")
			}
			want := st.Latest.Version
			fmt.Printf("Backing up and asking for %s...\n", want)
			var asked struct {
				Backup string `json:"backup"`
			}
			if err := c.Do(ctx, "POST", "/update", map[string]string{"version": want}, &asked); err != nil {
				return err
			}
			if asked.Backup != "" {
				fmt.Println("backup:", asked.Backup)
			}
			fmt.Printf("Installing and restarting; waiting for %s to answer...\n", want)
			return c.waitUpdated(ctx, want, time.Now(), timeout, now)
		},
	}
	cmd.Flags().BoolVar(&install, "install", false, "update the server to the latest release")
	cmd.Flags().BoolVar(&now, "now", false, "restart at once, cutting the executions and assistant answers still running")
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Minute, "how long to wait for the new version")
	return cmd
}

// waitUpdated asks the server until it runs want, or says the update
// failed. The server is away for a moment while it restarts. Before that it
// may wait for what still runs (exec.drain_timeout): the command says what,
// waits as long, and with now asks it not to wait.
func (c *Client) waitUpdated(ctx context.Context, want string, since time.Time, timeout time.Duration, now bool) error {
	deadline := time.Now().Add(timeout)
	told, cut := false, false
	for {
		var st updateStatus
		rctx, done := context.WithTimeout(ctx, 10*time.Second)
		err := c.Do(rctx, "GET", "/update", nil, &st)
		done()
		if err == nil {
			if st.Current == want {
				fmt.Printf("The server runs %s.\n", want)
				return nil
			}
			if l := st.Last; l != nil && l.Version == want && !l.OK && l.At.After(since.Add(-time.Minute)) {
				msg := "the update failed: " + l.Error
				if l.RolledBack {
					msg += " (the previous version is running again)"
				}
				return errors.New(msg)
			}
			if h, err := c.health(ctx); err == nil && h.Status == "draining" {
				switch {
				case now && !cut:
					if err := c.stopWaiting(ctx); err != nil {
						return err
					}
					cut = true
				case !now && !told:
					fmt.Println("Note: " + h.waiting() + "; capi admin update --now stops waiting")
					told = true
				}
				// Its wait is not the restart failing: wait as long as it does.
				if later := h.Until.Add(timeout); later.After(deadline) {
					deadline = later
				}
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s did not answer in time; see Settings > Updates in the panel, or the capivaraflow-update service on the server", want)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// serverHealth is what GET /health tells a signed-in caller.
type serverHealth struct {
	Status    string    `json:"status"`
	Version   string    `json:"version"`
	Running   int       `json:"running"`
	Answering int       `json:"answering"`
	Until     time.Time `json:"until"`
}

func (c *Client) health(ctx context.Context) (serverHealth, error) {
	var h serverHealth
	rctx, done := context.WithTimeout(ctx, 10*time.Second)
	defer done()
	err := c.Do(rctx, "GET", "/health", nil, &h)
	return h, err
}

// waiting says what a restarting server waits for, and until when (in
// lower case: it goes in an error, or after "Note: ").
func (h serverHealth) waiting() string {
	var what []string
	if h.Running > 0 {
		what = append(what, plural(h.Running, "execution", "executions"))
	}
	if h.Answering > 0 {
		what = append(what, plural(h.Answering, "assistant answer", "assistant answers"))
	}
	msg := "the server is restarting"
	if len(what) > 0 {
		msg += "; it lets " + strings.Join(what, " and ") + " finish first"
	}
	if !h.Until.IsZero() {
		msg += " (until " + h.Until.Local().Format("15:04") + " at the latest)"
	}
	return msg
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// stopWaiting asks a restarting server to stop now (POST /restart/now).
func (c *Client) stopWaiting(ctx context.Context) error {
	var cut struct {
		Executions int `json:"executionsCut"`
		Answers    int `json:"answersCut"`
	}
	if err := c.Do(ctx, "POST", "/restart/now", nil, &cut); err != nil {
		return err
	}
	msg := "Restarting now"
	if cut.Executions+cut.Answers > 0 {
		msg += fmt.Sprintf(": cut %d running executions and %d assistant answers", cut.Executions, cut.Answers)
	}
	fmt.Println(msg + ".")
	return nil
}

// restartingNow handles a server that is already restarting when capi
// update starts: with now it stops the wait and waits for the server to
// answer again; without, it says what the restart waits for.
func (c *Client) restartingNow(ctx context.Context, now bool, timeout time.Duration) (bool, error) {
	h, err := c.health(ctx)
	if err != nil || h.Status != "draining" {
		return false, nil
	}
	if !now {
		return true, errors.New(h.waiting() + "; capi admin update --now stops waiting")
	}
	announceTarget(c.Context, c.Server)
	if err := c.stopWaiting(ctx); err != nil {
		return true, err
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return true, ctx.Err()
		case <-time.After(2 * time.Second):
		}
		if h, err := c.health(ctx); err == nil && h.Status == "ok" {
			fmt.Printf("The server runs %s.\n", h.Version)
			return true, nil
		}
	}
	return true, fmt.Errorf("the server did not answer in %s; see capi local status on its machine", timeout)
}

// releaseList is what GET /update/releases answers.
type releaseList struct {
	Current  string           `json:"current"`
	Disabled bool             `json:"disabled"`
	Releases []update.Release `json:"releases"`
}

// releaseRow is one line of capi admin update list and capi self-update list.
type releaseRow struct {
	Version     string    `json:"version"`
	PublishedAt time.Time `json:"publishedAt"`
	Current     bool      `json:"current"`
	Newer       bool      `json:"newer"`
	URL         string    `json:"url,omitempty"`
}

// ReleaseRows marks, in a list of releases, the one running and the newer ones.
func ReleaseRows(list []update.Release, current string) []releaseRow {
	rows := []releaseRow{}
	for _, r := range list {
		rows = append(rows, releaseRow{Version: r.Version, PublishedAt: r.PublishedAt, URL: r.URL,
			Current: update.Compare(r.Version, current) == 0 && update.Valid(current),
			Newer:   olderThan(current, r.Version)})
	}
	return rows
}

// OlderShown is how many releases older than the installed one a list shows
// unless --all is given: the newer ones and the installed one always show.
const OlderShown = 3

// ShortReleases keeps the newer releases, the installed one and the OlderShown
// newest of the rest (rows come newest first), and says how many it left out.
func ShortReleases(rows []releaseRow) ([]releaseRow, int) {
	out, older, hidden := []releaseRow{}, 0, 0
	for _, r := range rows {
		if r.Newer || r.Current {
			out = append(out, r)
			continue
		}
		if older < OlderShown {
			out = append(out, r)
			older++
			continue
		}
		hidden++
	}
	return out, hidden
}

// ListReleases prints rows: a table cut short unless all, JSON/YAML whole.
func ListReleases(output string, rows []releaseRow, all bool) error {
	hidden := 0
	if !all && output != "json" && output != "yaml" {
		rows, hidden = ShortReleases(rows)
	}
	if err := PrintReleases(output, rows); err != nil {
		return err
	}
	if hidden > 0 {
		fmt.Fprintf(stderr, "… and %d older releases (--all lists them)\n", hidden)
	}
	return nil
}

// PrintReleases prints release rows as a table (or JSON/YAML).
func PrintReleases(output string, rows []releaseRow) error {
	return render(output, rows, func(t *table) {
		t.head("VERSION", "PUBLISHED", "")
		for _, r := range rows {
			note := ""
			switch {
			case r.Current:
				note = "installed"
			case r.Newer:
				note = "newer"
			}
			published := "-"
			if !r.PublishedAt.IsZero() {
				published = r.PublishedAt.Format("2006-01-02")
			}
			t.row(r.Version, published, note)
		}
	})
}

// thisMachine is where capi looks for a server on this machine. Tests
// replace it.
var thisMachine = update.ThisMachine

// IsServerMachine reports whether this machine runs a capivaraflow server
// (see update.Machine), and why.
func IsServerMachine() (bool, string) { return thisMachine().IsServer() }

// updateCmd updates the server of the current context, through its API.
func updateCmd() *cobra.Command {
	var yes, now bool
	var timeout time.Duration
	var auto, days string
	cmd := &cobra.Command{
		Use:   "update [VERSION]",
		Short: "Update the server of the current context (see capi status) to the latest or a chosen release",
		Long: `Updates the SERVER of the current context (see capi status; --context NAME
picks another), through its API. It does not touch this machine's capi: that is
"capi self-update".

It names the server and the versions and asks before going on (--yes skips the
question). The server then backs up, installs the release (its SHA-256
checked) and restarts, and the command waits until the new version answers. If
the new version does not come up, the server puts the previous one back and
the command says so.

Before it restarts, the server lets running executions and assistant answers
finish (up to exec.drain_timeout, 10 minutes); the command says what it waits
for and waits as long. --now restarts at once and cuts them. On a server that
is already restarting (an update asked for in the panel), "capi admin update --now"
stops that wait.

Without VERSION it installs the latest release; "capi admin update list" shows the
releases the server can install. It needs an instance administrator's API key
that is not read-only, and a server installed as a service.

--auto makes the server install new releases on its own, with the same backup
and rollback, at times of the server's clock:
  --auto HH:MM                  every day at that time
  --auto HH:MM --days mon-fri   only on those days (mon,wed,fri; sat; weekends)
  --auto "0 4 * * 1"            a cron line: minute hour day month weekday
--auto off goes back to only notifying; "capi admin update --auto show" prints the
schedule in words and the next run.`,
		Example: `  capi admin update
  capi admin update v0.1.29
  capi admin update list
  capi admin update --now
  capi admin update --context staging --yes
  capi admin update --auto 04:00
  capi admin update --auto 04:00 --days mon-fri
  capi admin update --auto "0 4 * * 1"
  capi admin update --auto show
  capi admin update --auto off`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if cmd.Flags().Changed("auto") {
				return autoUpdate(ctx, c, auto, days)
			}
			if cmd.Flags().Changed("days") {
				return errors.New("--days goes with --auto HH:MM, for example: capi admin update --auto 04:00 --days mon-fri")
			}
			// Already restarting (an update asked for in the panel, say).
			if done, err := c.restartingNow(ctx, now, timeout); done || err != nil {
				return err
			}
			var st updateStatus
			if err := c.Do(ctx, "GET", "/update?refresh=1", nil, &st); err != nil {
				return err
			}
			if st.Disabled {
				return errors.New("update checks are turned off on this server")
			}
			want := ""
			if len(args) == 1 {
				want = args[0]
				if !strings.HasPrefix(want, "v") {
					want = "v" + want
				}
				if !update.Valid(want) {
					return fmt.Errorf("%q is not a release version (see capi admin update list)", args[0])
				}
				if !olderThan(st.Current, want) {
					return fmt.Errorf("the server runs %s: %s is not newer, and going back is not supported", st.Current, want)
				}
				var rl releaseList
				if err := c.Do(ctx, "GET", "/update/releases", nil, &rl); err != nil {
					return err
				}
				found := false
				for _, r := range rl.Releases {
					found = found || r.Version == want
				}
				if !found {
					return fmt.Errorf("%s is not a published release (see capi admin update list)", want)
				}
			} else {
				if st.Error != "" {
					return errors.New("the server could not look for releases: " + st.Error)
				}
				if !st.Available || st.Latest == nil {
					announceTarget(c.Context, c.Server)
					fmt.Printf("The server runs %s, the latest release.\n", st.Current)
					return nil
				}
				want = st.Latest.Version
			}
			if !st.CanApply {
				return errors.New("this server cannot update itself (it is not installed as a service); on its machine run: sudo capi local recover --install " + want)
			}
			announceTarget(c.Context, c.Server)
			if err := confirm(yes, fmt.Sprintf("Server: %s → %s. Back up, install and restart?", st.Current, want)); err != nil {
				return err
			}
			fmt.Printf("Backing up and asking for %s...\n", want)
			var asked struct {
				Backup string `json:"backup"`
			}
			if err := c.Do(ctx, "POST", "/update", map[string]string{"version": want}, &asked); err != nil {
				return err
			}
			if asked.Backup != "" {
				fmt.Println("backup:", asked.Backup)
			}
			fmt.Printf("Installing and restarting; waiting for %s to answer...\n", want)
			if err := c.waitUpdated(ctx, want, time.Now(), timeout, now); err != nil {
				return err
			}
			if olderThan(Version, want) {
				if server, _ := IsServerMachine(); !server {
					fmt.Printf("This machine's capi is %s, older than the server now: capi self-update\n", Version)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask before updating")
	cmd.Flags().BoolVar(&now, "now", false, "restart at once, cutting the executions and assistant answers still running; on a server that is already restarting, stop its wait")
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Minute, "how long to wait for the new version")
	cmd.Flags().StringVar(&auto, "auto", "", `install new releases on their own: HH:MM (every day, or the --days), a cron line "M H * * D" (server time); off to only notify; show to print the setting`)
	cmd.Flags().StringVar(&days, "days", "", "with --auto HH:MM: the days of the week, as mon-fri, mon,wed,fri or sat")
	cmd.AddCommand(updateListCmd())
	return cmd
}

// autoSchedule turns what follows --auto (and --days) into a cron line:
// HH:MM is every day at that time, or on the --days; 5 fields are a cron line
// as they are (the server checks them).
func autoSchedule(value, days string) (string, error) {
	if f := strings.Fields(value); len(f) == 5 {
		if strings.TrimSpace(days) != "" {
			return "", errors.New("--days goes with --auto HH:MM, not with a cron line (its last field is the weekday)")
		}
		return strings.Join(f, " "), nil
	}
	h, m, err := update.ParseHHMM(value)
	if err != nil {
		return "", fmt.Errorf("--auto takes HH:MM (for example 04:00), a cron line of 5 fields (for example \"0 4 * * 1\"), off or show; %q is none of them", value)
	}
	dow, err := cronDays(days)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d %d * * %s", m, h, dow), nil
}

// autoUpdate shows or changes whether the server installs new releases on its
// own: "show", "off", a time of day HH:MM (with days) or a cron line.
func autoUpdate(ctx context.Context, c *Client, value, days string) error {
	var st struct {
		Mode        string `json:"mode"`
		Schedule    string `json:"schedule"`
		At          string `json:"at"`
		Unavailable string `json:"unavailable"`
		Next        string `json:"next"`
	}
	value = strings.TrimSpace(strings.ToLower(value))
	switch value {
	case "show", "":
		if strings.TrimSpace(days) != "" {
			return errors.New("--days goes with --auto HH:MM, for example: capi admin update --auto 04:00 --days mon-fri")
		}
	case "off", "notify":
		if err := c.Do(ctx, "GET", "/update/auto", nil, &st); err != nil {
			return err
		}
		in := map[string]string{"mode": "notify", "at": st.At}
		if st.Schedule != "" {
			in["schedule"] = st.Schedule // kept for when it is turned on again
		}
		announceTarget(c.Context, c.Server)
		if err := c.Do(ctx, "PUT", "/update/auto", in, nil); err != nil {
			return err
		}
	default:
		sched, err := autoSchedule(value, days)
		if err != nil {
			return err
		}
		announceTarget(c.Context, c.Server)
		if err := c.Do(ctx, "PUT", "/update/auto", map[string]string{"mode": "auto", "schedule": sched}, nil); err != nil {
			return err
		}
	}
	if err := c.Do(ctx, "GET", "/update/auto", nil, &st); err != nil {
		return err
	}
	sched := st.Schedule
	if sched == "" {
		sched, _ = update.DailyAt(st.At) // a server from before schedules
	}
	if st.Mode == "auto" {
		line := "Automatic updates: on, " + describeSchedule(sched) + " (server time)"
		if st.Next != "" {
			line = "Automatic updates: on, " + describeSchedule(sched) + " (next: " + sayWhen(st.Next) + ", server time)"
		}
		fmt.Println(line + ".")
	} else {
		fmt.Println("Automatic updates: off (the server only says when a release is out).")
	}
	if st.Unavailable != "" {
		fmt.Println("Not available on this server:", st.Unavailable)
	}
	return nil
}

// updateListCmd lists the releases the server of the current context can install.
func updateListCmd() *cobra.Command {
	var output string
	var all bool
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List the releases the server of the current context can install (newer ones marked)",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var rl releaseList
			if err := c.Do(cmd.Context(), "GET", "/update/releases", nil, &rl); err != nil {
				return err
			}
			if rl.Disabled {
				return errors.New("update checks are turned off on this server")
			}
			if !quiet {
				fmt.Fprintf(stderr, "Releases for %s (%s), which runs %s:\n", c.Context, c.Server, rl.Current)
			}
			return ListReleases(output, ReleaseRows(rl.Releases, rl.Current), all)
		},
	}
	outputFlag(cmd, &output)
	cmd.Flags().BoolVar(&all, "all", false, "list every release, not only the newer ones, the installed one and the "+fmt.Sprint(OlderShown)+" before it")
	return cmd
}
