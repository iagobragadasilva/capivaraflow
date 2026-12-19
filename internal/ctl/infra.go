package ctl

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// InfraCommand builds `capi infra`: what concerns the infrastructure as a
// whole (events, use of CPU and memory) and the containers workflows start.
// Each kind has its own group (capi infra deployment, capi infra route…).
func InfraCommand(annotations map[string]string) *cobra.Command {
	root := &cobra.Command{
		Use:   "infra",
		Short: "Infrastructure as a whole: the overview, events, CPU and memory, resources with no owner, and the containers",
		Long: `Each kind of infrastructure has its own commands with the same verbs:
capi infra pod, deployment, service, route, domain, job, volume, secret, config, network,
image, build (list, show, create, edit, delete, and their actions).
Files: capi apply -f, capi diff -f, capi export --kind KIND.

capi infra has what concerns all of them.`,
		Example: `  capi infra
  capi infra status -o json
  capi infra events --kind deployment --warnings
  capi infra top
  capi infra containers
  capi infra orphans`,
		Annotations:  annotations,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		// Alone, it shows the overview.
		RunE: func(cmd *cobra.Command, _ []string) error { return showStatus(cmd, "table") },
	}
	root.AddCommand(infraStatusCmd(), containersCmd(), eventsCmd(), topCmd(), orphansCmd())
	return root
}

// exec runs a command through an exec endpoint (path, below the
// workspace) and copies its output; it returns the command's exit code.
func (c *Client) exec(ctx context.Context, path string, body map[string]any, stdout, stderr io.Writer) (int, error) {
	raw, _ := json.Marshal(body)
	resp, err := c.Stream(ctx, "POST", c.ws(path), strings.NewReader(string(raw)), "application/json")
	if err != nil {
		return -1, err
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(resp.Body)
	for {
		var ev struct {
			Stream   string `json:"stream"`
			Text     string `json:"text"`
			ExitCode *int   `json:"exitCode"`
			Error    string `json:"error"`
		}
		if err := dec.Decode(&ev); err != nil {
			return -1, errors.New("the connection ended before the command did")
		}
		switch {
		case ev.Error != "":
			return -1, errors.New(ev.Error)
		case ev.ExitCode != nil:
			return *ev.ExitCode, nil
		case ev.Stream == "stderr":
			fmt.Fprint(stderr, ev.Text)
		default:
			fmt.Fprint(stdout, ev.Text)
		}
	}
}

// --- containers ---------------------------------------------------------------

type containerInfo struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Image      string            `json:"image"`
	State      string            `json:"state"`
	ExitCode   int               `json:"exitCode"`
	CreatedAt  time.Time         `json:"createdAt"`
	StartedAt  *time.Time        `json:"startedAt"`
	Labels     map[string]string `json:"labels"`
	Network    string            `json:"network"`
	Note       string            `json:"note"`
	FinishedAt *time.Time        `json:"finishedAt"`
}

func containersCmd() *cobra.Command {
	var output string
	var all bool
	cmd := &cobra.Command{
		Use:     "containers",
		Aliases: []string{"container", "ps"},
		Short:   "List containers (applications, jobs, code steps)",
		Example: `  capi infra containers
  capi infra containers --all -o json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var list []containerInfo
			if err := c.Do(cmd.Context(), "GET", c.ws("/containers"), nil, &list); err != nil {
				return err
			}
			if !all {
				kept := list[:0]
				for _, ct := range list {
					if ct.State == "running" {
						kept = append(kept, ct)
					}
				}
				list = kept
			}
			return render(output, list, func(t *table) {
				t.head("NAME", "IMAGE", "STATE", "FOR", "STARTED")
				for _, ct := range list {
					state := ct.State
					if state == "exited" {
						state = fmt.Sprintf("exited (%d)", ct.ExitCode)
					}
					started := time.Time{}
					if ct.StartedAt != nil {
						started = *ct.StartedAt
					}
					t.row(ct.Name, ct.Image, state, ownerOf(ct), ago(started))
				}
			})
		},
	}
	cmd.Flags().BoolVarP(&all, "all", "a", false, "also stopped containers")
	cmd.Flags().StringVarP(&output, "output", "o", "table", "table, json or yaml")
	cmd.AddCommand(containerLogsCmd(), containerExecCmd(), containerActionCmd("stop"), containerActionCmd("start"), containerRemoveCmd(), topCmd())
	return cmd
}

// ownerOf says what a container belongs to, from its labels. Application
// and job containers are named NAME-SUFFIX after their owner.
func ownerOf(ct containerInfo) string {
	owner := ct.Name
	if i := strings.LastIndex(owner, "-"); i > 0 {
		owner = owner[:i]
	}
	switch {
	case ct.Labels["io.capivaraflow.service"] != "":
		return "pod " + owner
	case ct.Labels["io.capivaraflow.job"] != "":
		return "job " + owner
	case ct.Labels["io.capivaraflow.workflow"] != "":
		return "workflow"
	}
	return "-"
}

func containerLogsCmd() *cobra.Command {
	var tail int
	cmd := &cobra.Command{
		Use:     "logs CONTAINER",
		Short:   "Show what a container wrote",
		Example: `  capi infra containers logs web-1a2b --tail 50`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var lines []struct {
				Stream string `json:"stream"`
				Text   string `json:"text"`
			}
			if err := c.Do(cmd.Context(), "GET", c.ws(fmt.Sprintf("/containers/%s/logs?tail=%d", url.PathEscape(args[0]), tail)), nil, &lines); err != nil {
				return err
			}
			for _, l := range lines {
				out := os.Stdout
				if l.Stream == "stderr" {
					out = os.Stderr
				}
				fmt.Fprintln(out, l.Text)
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&tail, "tail", 300, "how many of the last lines")
	return cmd
}

func containerExecCmd() *cobra.Command {
	var env []string
	var workDir, user string
	var tty, interactive bool
	cmd := &cobra.Command{
		Use:   "exec CONTAINER -- COMMAND [ARGS...]",
		Short: "Run a command inside a running container",
		Long: `Run a command inside a running container, in its files and network, and
print what it writes. The command exits with the command's exit code. Input
piped to capivaraflow is passed to the command. With -it the command gets a
terminal joined to this one, as a shell or an editor needs (keys go as they
are typed; closed after 30 minutes with nothing typed).`,
		Example: `  capi infra containers exec web-1a2b -- ls -la /app
  capi infra containers exec db-9f3c -u postgres -- psql -c 'select 1'
  echo 'print(1+1)' | capi infra containers exec tools-1 -- python3 -
  capi infra containers exec -it web-1a2b -- sh`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			if tty {
				if workDir != "" || len(env) > 0 {
					return errors.New("-t does not take --workdir or --env; set them in the shell")
				}
				code, err := c.terminal(cmd.Context(), "/containers/"+url.PathEscape(args[0])+"/shell", args[1:], user)
				if err != nil {
					return err
				}
				if code != 0 {
					os.Exit(code)
				}
				return nil
			}
			body := map[string]any{"cmd": args[1:], "workDir": workDir, "user": user}
			if len(env) > 0 {
				m := map[string]string{}
				for _, kv := range env {
					k, v, _ := strings.Cut(kv, "=")
					m[k] = v
				}
				body["env"] = m
			}
			if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice == 0 {
				data, err := io.ReadAll(io.LimitReader(os.Stdin, 16<<20))
				if err != nil {
					return err
				}
				body["stdin"] = string(data)
			}
			code, err := c.exec(cmd.Context(), "/containers/"+url.PathEscape(args[0])+"/exec", body, os.Stdout, os.Stderr)
			if err != nil {
				return err
			}
			if code != 0 {
				os.Exit(code)
			}
			return nil
		},
	}
	cmd.Flags().StringArrayVarP(&env, "env", "e", nil, "environment variable, KEY=VALUE (repeatable)")
	cmd.Flags().StringVarP(&workDir, "workdir", "w", "", "folder to run in (default: the container's)")
	cmd.Flags().StringVarP(&user, "user", "u", "", "user to run as (default: the container's; root, a name or uid[:gid])")
	cmd.Flags().BoolVarP(&tty, "tty", "t", false, "give the command a terminal joined to this one")
	cmd.Flags().BoolVarP(&interactive, "interactive", "i", false, "keep input open (implied by -t; here so that -it works)")
	return cmd
}

func containerActionCmd(action string) *cobra.Command {
	return &cobra.Command{
		Use:   action + " CONTAINER",
		Short: map[string]string{"stop": "Stop a container", "start": "Start a stopped container"}[action],
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			if err := c.Do(cmd.Context(), "POST", c.ws("/containers/"+url.PathEscape(args[0])+"/"+action), nil, nil); err != nil {
				return err
			}
			fmt.Println(args[0], map[string]string{"stop": "stopped", "start": "started"}[action])
			return nil
		},
	}
}

func containerRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "rm CONTAINER",
		Aliases: []string{"remove"},
		Short:   "Remove a container (applications start a new one)",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			if err := c.Do(cmd.Context(), "DELETE", c.ws("/containers/"+url.PathEscape(args[0])), nil, nil); err != nil {
				return err
			}
			fmt.Println(args[0], "removed")
			return nil
		},
	}
}

// --- images ---------------------------------------------------------------

func shortID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func imageBuildCmd() *cobra.Command {
	var tag, file, recipe string
	var buildArgs []string
	var noCache bool
	cmd := &cobra.Command{
		Use:   "build -t NAME [FOLDER]",
		Short: "Build an image from a folder with a Dockerfile or a recipe",
		Long: `Build an image on the server from a folder of this machine (the build
context, sent as an archive). The folder needs a Dockerfile, or pass one with
-f; --recipe takes capivaraflow's YAML recipe instead (see "capi explain
image"). The image is named local/NAME; pods, deployments and jobs use it so.

A .dockerignore in the folder leaves out the files it lists.`,
		Example: `  capi infra image build -t video-tools ./video
  capi infra image build -t api -f deploy/Dockerfile --build-arg VERSION=1.2 .
  capi infra image build -t tools --recipe tools.yaml`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if tag == "" {
				return errors.New("name the image with -t NAME")
			}
			tag = strings.TrimSuffix(strings.TrimPrefix(tag, "local/"), ":latest")
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}
			fields := map[string]string{"name": tag}
			switch {
			case recipe != "":
				data, err := os.ReadFile(recipe)
				if err != nil {
					return err
				}
				fields["recipe"] = string(data)
			default:
				if file == "" {
					file = filepath.Join(dir, "Dockerfile")
				}
				data, err := os.ReadFile(file)
				if err != nil {
					return fmt.Errorf("no Dockerfile: %w (pass -f FILE or --recipe FILE)", err)
				}
				fields["dockerfile"] = string(data)
			}
			if len(buildArgs) > 0 {
				m := map[string]string{}
				for _, a := range buildArgs {
					k, v, ok := strings.Cut(a, "=")
					if !ok {
						v = os.Getenv(k)
					}
					m[k] = v
				}
				raw, _ := json.Marshal(m)
				fields["args"] = string(raw)
			}
			if noCache {
				fields["nocache"] = "1"
			}
			c, err := connect()
			if err != nil {
				return err
			}
			return c.Build(cmd.Context(), dir, recipe == "" || len(args) == 1, fields, os.Stdout)
		},
	}
	cmd.Flags().StringVarP(&tag, "tag", "t", "", "image name (becomes local/NAME)")
	cmd.Flags().StringVarP(&file, "file", "f", "", "Dockerfile (default: FOLDER/Dockerfile)")
	cmd.Flags().StringVar(&recipe, "recipe", "", "capivaraflow YAML recipe instead of a Dockerfile")
	cmd.Flags().StringArrayVar(&buildArgs, "build-arg", nil, "ARG value, KEY=VALUE (repeatable)")
	cmd.Flags().BoolVar(&noCache, "no-cache", false, "run every step again")
	return cmd
}

// Build sends a folder as build context with the form fields of
// POST /images/build (name, dockerfile or recipe, args, nocache) and writes
// the build's output to out as it goes.
func (c *Client) Build(ctx context.Context, dir string, withContext bool, fields map[string]string, out io.Writer) error {
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		err := func() error {
			for k, v := range fields {
				if err := mw.WriteField(k, v); err != nil {
					return err
				}
			}
			if withContext {
				part, err := mw.CreateFormFile("context", "context.tar.gz")
				if err != nil {
					return err
				}
				if err := tarDir(dir, part); err != nil {
					return err
				}
			}
			return mw.Close()
		}()
		pw.CloseWithError(err)
	}()
	resp, err := c.Stream(ctx, "POST", c.ws("/images/build"), pr, mw.FormDataContentType())
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if rest, ok := strings.CutPrefix(line, "result: "); ok {
			if msg, failed := strings.CutPrefix(rest, "error "); failed {
				return errors.New(msg)
			}
			return nil // the build's last line already said what was built
		}
		fmt.Fprintln(out, line)
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return errors.New("the build ended without a result (see the server log)")
}

// tarDir writes a folder as a gzip tar, leaving out what .dockerignore lists
// and .git.
func tarDir(dir string, w io.Writer) error {
	ignore := readIgnore(filepath.Join(dir, ".dockerignore"))
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil || rel == "." {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == ".git" || ignored(ignore, rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		link := ""
		if info.Mode()&fs.ModeSymlink != 0 {
			if link, err = os.Readlink(p); err != nil {
				return err
			}
		}
		hdr, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return nil // sockets and the like are left out
		}
		hdr.Name, hdr.Uid, hdr.Gid, hdr.Uname, hdr.Gname = rel, 0, 0, "", ""
		if d.IsDir() {
			hdr.Name += "/"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			_, err = io.Copy(tw, f)
			f.Close()
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

func readIgnore(file string) []string {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	var out []string
	for _, l := range strings.Split(string(data), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") || strings.HasPrefix(l, "!") {
			continue
		}
		out = append(out, strings.Trim(filepath.ToSlash(l), "/"))
	}
	return out
}

// ignored matches a path, or any folder above it, against the patterns.
func ignored(patterns []string, rel string) bool {
	for _, pat := range patterns {
		for p := rel; p != "." && p != ""; p = filepath.ToSlash(filepath.Dir(p)) {
			if ok, _ := filepath.Match(pat, p); ok {
				return true
			}
			if pat == "**" || strings.HasPrefix(pat, "**/") && func() bool { ok, _ := filepath.Match(strings.TrimPrefix(pat, "**/"), filepath.Base(p)); return ok }() {
				return true
			}
		}
	}
	return false
}

// --- volumes ---------------------------------------------------------------

// --- networks ---------------------------------------------------------------
