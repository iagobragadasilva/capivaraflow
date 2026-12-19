package container

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"capivaraflow/internal/container/signals"
	"capivaraflow/internal/oci"
)

// Native is the built-in engine. Every container is a set of Linux
// namespaces (user, mount, PID, UTS, IPC and, for NetworkNone, network)
// around an overlay of the image's root filesystem, with capivaraflow's own
// binary as PID 1. It needs no root: the capi local user becomes root inside the
// container only.
type Native struct {
	root   string // <data>/containers
	images *oci.Store
	log    *slog.Logger
	cg     *cgroups

	ids    *idMap
	idNote string // why containers have a single user, when they do
	nets   *networks

	mu   sync.Mutex
	ctrs map[string]*native

	usage usageSampler
	gcMu  sync.Mutex // one image collection at a time

	// BeforePull runs before an image is downloaded for a container or a
	// pull (not for builds): the image collector frees disk there.
	BeforePull func(ctx context.Context)
}

type native struct {
	Info
	Spec     Spec `json:"spec"`
	netAddrs netAddrs
	dir      string
	done     chan struct{}
	proc     *os.Process
	closers  []io.Closer
}

// state.json
type nativeState struct {
	Info Info      `json:"info"`
	Spec Spec      `json:"spec"`
	Net  *netAddrs `json:"net,omitempty"`
}

var nameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

// NewNative opens the built-in engine under root and adopts containers that
// kept running while capivaraflow was down.
func NewNative(root string, log *slog.Logger) (*Native, error) {
	if os.Geteuid() == 0 {
		return nil, fmt.Errorf("%w: run capivaraflow as a regular user (for example a dedicated \"capivaraflow\" system user); the built-in engine maps that user to root inside containers", ErrUnsupported)
	}
	ids, note := detectIDMap()
	if ids.Multi() {
		if err := ids.helper(helperIDs, "", 0, 10*time.Second); err != nil {
			note = "mapping a range of users failed: " + err.Error()
			ids = &idMap{uid: ids.uid, gid: ids.gid}
		}
	}
	if err := ids.helper(helperProbe, "", syscall.CLONE_NEWNS, 10*time.Second); err != nil {
		return nil, fmt.Errorf("%w: user namespaces are not available (%v)", ErrUnsupported, err)
	}
	if note != "" && log != nil {
		log.Info("containers run with a single user (root) inside", "reason", note)
	}
	images, err := oci.NewStore(filepath.Join(root, "images"))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(root, "run"), 0o700); err != nil {
		return nil, err
	}
	n := &Native{root: root, images: images, log: log, ctrs: map[string]*native{}, ids: ids, idNote: note, nets: newNetworks(root, log)}
	if ids.Multi() {
		// Layers keep their files' owners (unpacked as root of the
		// containers' namespace), and only that namespace can remove them.
		images.Unpack = func(dir string, r io.Reader, lowers []string) error {
			// The helper gets the layer, then the layers below it (for hard
			// links to their files), one absolute path per line.
			dirs := append([]string{dir}, lowers...)
			for _, p := range dirs {
				if !filepath.IsAbs(p) || strings.Contains(p, "\n") {
					return fmt.Errorf("bad layer dir %q", p)
				}
			}
			return ids.helperIn(helperUnpack, strings.Join(dirs, "\n"), 0, time.Hour, r)
		}
		images.RemoveTree = n.removeTree
	}
	n.cg = newCgroups(log)
	n.adopt()
	return n, nil
}

// ImageStore gives access to the image store.
func (n *Native) ImageStore() *oci.Store { return n.images }

func (n *Native) Name() string { return "built-in" }

// LimitsNote explains when CPU/memory limits are not enforced.
func (n *Native) LimitsNote() string { return n.cg.note }

func (n *Native) EnsureImage(ctx context.Context, image string, auth Auth, always bool, progress Progress) error {
	if _, err := n.images.Get(image); err != nil || always {
		n.beforePull(ctx)
	}
	_, err := n.images.Ensure(ctx, image, auth, always, oci.Progress(progress))
	return err
}

func (n *Native) beforePull(ctx context.Context) {
	if n.BeforePull != nil {
		n.BeforePull(ctx)
	}
}

// Usage measures running containers placed in their own cgroup.
func (n *Native) Usage(ctx context.Context, ids []string) ([]Usage, error) {
	if n.cg.base == "" {
		return nil, ErrUsageUnavailable
	}
	names := map[string]string{}
	var measured []string
	for _, id := range ids {
		c, err := n.find(id)
		if err != nil {
			continue
		}
		info := n.snapshot(c)
		if info.Running() && info.Limited {
			names[info.ID] = info.Name
			measured = append(measured, info.ID)
		}
	}
	return n.usage.measure(ctx, measured, names, n.cg.read), nil
}

func (n *Native) Run(ctx context.Context, s Spec) (Info, error) {
	c, err := n.create(ctx, s)
	if err != nil {
		return Info{}, err
	}
	if err := n.start(c); err != nil {
		n.cleanup(c)
		return Info{}, err
	}
	return n.snapshot(c), nil
}

func (n *Native) RunOnce(ctx context.Context, s Spec) (Result, error) {
	s.AutoRemove = false
	c, err := n.create(ctx, s)
	if err != nil {
		return Result{}, err
	}
	defer n.cleanup(c)
	if err := n.start(c); err != nil {
		return Result{}, err
	}
	select {
	case <-c.done:
	case <-ctx.Done():
		_ = n.kill(c, 0)
		<-c.done
		return Result{}, ctx.Err()
	}
	lines, err := readLogs(c.dir, 0)
	if err != nil {
		return Result{}, err
	}
	out, errOut := SplitLogs(lines)
	if b, _ := os.ReadFile(filepath.Join(c.dir, "init.log")); len(b) > 0 {
		errOut += string(b)
	}
	return Result{Stdout: out, Stderr: errOut, ExitCode: n.snapshot(c).ExitCode}, nil
}

// create prepares the container directory without starting it.
func (n *Native) create(ctx context.Context, s Spec) (*native, error) {
	if s.Name != "" && !nameRe.MatchString(s.Name) {
		return nil, fmt.Errorf("invalid container name %q", s.Name)
	}
	if s.Network == "" {
		s.Network = NetworkNone
	}
	if isNamed(s.Network) && !nameRe.MatchString(s.Network) {
		return nil, fmt.Errorf("invalid network name %q", s.Network)
	}
	if s.StopSignal != "" {
		if _, err := signals.Parse(s.StopSignal); err != nil {
			return nil, fmt.Errorf("stop signal: %w", err)
		}
	}
	var img oci.Image
	var err error
	if s.rootfs != nil {
		img = *s.rootfs
	} else {
		img, err = n.images.Get(s.Image)
		if errors.Is(err, oci.ErrNotFound) {
			n.beforePull(ctx)
			img, err = n.images.Pull(ctx, s.Image, Auth{}, nil)
		}
		if err != nil {
			return nil, err
		}
		n.images.Touch(img.ID)
	}
	n.mu.Lock()
	if s.Name != "" {
		for _, c := range n.ctrs {
			if c.Name == s.Name {
				n.mu.Unlock()
				return nil, fmt.Errorf("a container named %q already exists", s.Name)
			}
		}
	}
	id := newID()
	if s.Name == "" {
		s.Name = "capivaraflow-" + id[:8]
	}
	stopSig, sigNote := stopSignal(s.StopSignal, img.Config.Config.StopSignal)
	c := &native{Info: Info{ID: id, Name: s.Name, Image: s.Image, ImageID: img.ID, State: "created", CreatedAt: time.Now().UTC(),
		Labels: s.Labels, Ports: s.Ports, Network: s.Network, Engine: n.Name(), StopSignal: signals.Name(stopSig), Note: sigNote},
		Spec: s, dir: filepath.Join(n.root, "run", id)}
	n.ctrs[id] = c
	n.mu.Unlock()
	if isNamed(s.Network) {
		addrs, err := n.nets.allocate(s.Network, n.takenAddrs(s.Network))
		if err != nil {
			n.mu.Lock()
			delete(n.ctrs, id)
			n.mu.Unlock()
			return nil, err
		}
		p, _ := netip.ParsePrefix(addrs.Address)
		n.mu.Lock()
		c.netAddrs, c.IP = addrs, p.Addr().String()
		n.mu.Unlock()
	}

	fail := func(err error) (*native, error) {
		n.cleanup(c)
		return nil, err
	}
	// upper becomes the container's / (overlay takes the root's mode from
	// it), so it must let every container user in; the container directory
	// above it stays 0700 and keeps other users of the server out.
	for d, mode := range map[string]os.FileMode{"upper": 0o755, "work": 0o700, "merged": 0o755} {
		if err := os.MkdirAll(filepath.Join(c.dir, d), mode); err != nil {
			return fail(err)
		}
	}
	for p, body := range s.Files {
		target, err := oci.SecureJoin(filepath.Join(c.dir, "upper"), p)
		if err != nil {
			return fail(err)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fail(err)
		}
		mode := os.FileMode(0o644)
		if m, ok := s.FileModes[p]; ok {
			mode = os.FileMode(m) & os.ModePerm
		}
		if err := os.WriteFile(target, body, mode); err != nil {
			return fail(err)
		}
		if err := os.Chmod(target, mode); err != nil { // not narrowed by the umask
			return fail(err)
		}
	}
	args := append(append([]string{}, img.Config.Config.Entrypoint...), img.Config.Config.Cmd...)
	if len(s.Entrypoint) > 0 {
		args = append(append([]string{}, s.Entrypoint...), s.Cmd...)
	} else if len(s.Cmd) > 0 {
		args = append(append([]string{}, img.Config.Config.Entrypoint...), s.Cmd...)
	}
	host := s.Hostname
	if host == "" {
		host = s.Name
	}
	env := map[string]string{"PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOSTNAME": host}
	for _, kv := range img.Config.Config.Env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	for k, v := range s.Env {
		env[k] = v
	}
	if _, ok := env["HOME"]; !ok {
		env["HOME"] = "/root"
	}
	envList := make([]string, 0, len(env))
	for k, v := range env {
		envList = append(envList, k+"="+v)
	}
	sort.Strings(envList)
	wd := s.WorkDir
	if wd == "" {
		wd = img.Config.Config.WorkingDir
	}
	user := s.User
	if user == "" {
		user = img.Config.Config.User
	}
	uid, gid := 0, 0
	if user != "" && user != "0" && user != "root" && user != "0:0" {
		if n.ids.Multi() {
			var err error
			if uid, gid, err = resolveUser(img.Lowers, user); err != nil {
				return fail(err)
			}
			if uid >= n.ids.Size() || gid >= n.ids.Size() {
				return fail(fmt.Errorf("user %q (%d:%d) is outside the %d users containers have", user, uid, gid, n.ids.Size()))
			}
		} else {
			c.Note = joinNote(c.Note, fmt.Sprintf("runs as root inside the container instead of user %q (%s)", user, n.idNote))
		}
	}
	if err := s.HostAccess(); err != nil {
		return fail(err)
	}
	for i, m := range s.Mounts {
		if filepath.IsAbs(m.Source) {
			continue
		}
		// A plain name is a volume: a directory capivaraflow keeps for it.
		if !nameRe.MatchString(m.Source) {
			return fail(fmt.Errorf("volume name %q is invalid (use letters, digits, . _ -) or give an absolute host path", m.Source))
		}
		vol, err := n.volumeDir(m.Source)
		if err != nil {
			return fail(err)
		}
		s.Mounts[i].Source = vol
	}
	c.Spec.Mounts = s.Mounts
	helpers, err := n.prepareHelpers(ctx, c, s, host)
	if err != nil {
		return fail(err)
	}
	lower, base := lowerDirs(img.Lowers)
	cfg := initConfig{Lower: lower, LowerBase: base, Upper: filepath.Join(c.dir, "upper"), Work: filepath.Join(c.dir, "work"),
		Merged: filepath.Join(c.dir, "merged"), Args: args, Env: envList, WorkDir: wd, Hostname: host, Network: s.Network, Mounts: s.Mounts,
		UID: uid, GID: gid, MappedIDs: n.ids.Multi(), LogMaxSize: s.LogMaxSizeMB << 20, LogMaxFiles: s.LogMaxFiles,
		ReadOnly: s.ReadOnly, Tmpfs: s.Tmpfs, DNS: s.DNS, Hosts: s.Hosts, Helpers: helpers}
	if c.netAddrs.Address != "" {
		a := c.netAddrs
		cfg.Net = &a
	}
	raw, _ := json.MarshalIndent(cfg, "", "  ")
	if err := os.WriteFile(filepath.Join(c.dir, "config.json"), raw, 0o600); err != nil {
		return fail(err)
	}
	n.save(c)
	return c, nil
}

// start launches init for a created or exited container.
func (n *Native) start(c *native) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	gateR, gateW, err := os.Pipe()
	if err != nil {
		return err
	}
	defer gateR.Close()
	initLog, err := os.OpenFile(filepath.Join(c.dir, "init.log"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		gateW.Close()
		return err
	}
	defer initLog.Close()
	_ = os.Remove(filepath.Join(c.dir, "exit"))
	cmd := exec.Command(self, InitArg, c.dir)
	cmd.Stdout, cmd.Stderr = initLog, initLog
	idsR, idsW, err := os.Pipe()
	if err != nil {
		gateW.Close()
		return err
	}
	defer idsR.Close()
	defer idsW.Close()
	cmd.ExtraFiles = []*os.File{gateR, idsR}
	flags := syscall.CLONE_NEWNS | syscall.CLONE_NEWPID | syscall.CLONE_NEWUTS | syscall.CLONE_NEWIPC
	if c.Spec.Network != NetworkHost {
		flags |= syscall.CLONE_NEWNET
	}
	cmd.SysProcAttr = n.ids.sysProcAttr(uintptr(flags))
	cmd.SysProcAttr.Setsid = true
	if err := cmd.Start(); err != nil {
		gateW.Close()
		return fmt.Errorf("start container: %w", err)
	}
	if n.ids.Multi() {
		if err := n.ids.apply(cmd.Process.Pid); err != nil {
			gateW.Close()
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return fmt.Errorf("start container: %w", err)
		}
	}
	_, _ = idsW.Write([]byte{1})
	idsW.Close()
	if isNamed(c.Spec.Network) {
		if err := n.attachNetwork(c); err != nil {
			gateW.Close()
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			n.runClosers(c)
			if b, _ := os.ReadFile(filepath.Join(c.dir, "init.log")); len(b) > 0 {
				err = fmt.Errorf("%w (%s)", err, strings.TrimSpace(string(b)))
			}
			return fmt.Errorf("start container: %w", err)
		}
	}
	limited := n.cg.place(c.ID, cmd.Process.Pid, c.Spec)
	_, _ = gateW.Write([]byte{1})
	gateW.Close()

	now := time.Now().UTC()
	n.mu.Lock()
	c.State, c.Pid, c.StartedAt, c.FinishedAt, c.ExitCode, c.Limited = "running", cmd.Process.Pid, &now, nil, 0, limited
	c.proc = cmd.Process
	c.done = make(chan struct{})
	n.mu.Unlock()
	n.save(c)
	n.publish(c)
	go func() {
		_ = cmd.Wait()
		n.exited(c, cmd.ProcessState)
	}()
	return nil
}

// runClosers releases what a running container held (port listeners, its
// place on a network).
func (n *Native) runClosers(c *native) {
	n.mu.Lock()
	closers := c.closers
	c.closers = nil
	n.mu.Unlock()
	for _, cl := range closers {
		cl.Close()
	}
}

// exited records the end of a container and removes it when asked.
func (n *Native) exited(c *native, ps *os.ProcessState) {
	code := -1
	if b, err := os.ReadFile(filepath.Join(c.dir, "exit")); err == nil {
		if v, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			code = v
		}
	}
	if code < 0 && ps != nil {
		if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			code = 128 + int(ws.Signal())
		} else {
			code = ps.ExitCode()
		}
	}
	now := time.Now().UTC()
	n.mu.Lock()
	c.State, c.ExitCode, c.FinishedAt, c.Pid = "exited", code, &now, 0
	done := c.done
	n.mu.Unlock()
	n.runClosers(c)
	n.cg.remove(c.ID)
	n.save(c)
	if done != nil {
		close(done)
	}
	if c.Spec.AutoRemove {
		n.cleanup(c)
	}
}

func (n *Native) Start(ctx context.Context, id string) error {
	c, err := n.find(id)
	if err != nil {
		return err
	}
	if n.snapshot(c).Running() {
		return nil
	}
	return n.start(c)
}

func (n *Native) Stop(ctx context.Context, id string, timeout time.Duration) error {
	c, err := n.find(id)
	if err != nil {
		return err
	}
	n.mu.Lock()
	spec := c.Spec
	n.mu.Unlock()
	return n.kill(c, stopTimeout(timeout, spec))
}

// kill stops a container the way Docker and Kubernetes do: the stop signal
// goes to init, which passes it to the workload; after timeout (or at once
// when timeout is 0) SIGKILL goes to init, which ends every process of the
// container's PID namespace.
func (n *Native) kill(c *native, timeout time.Duration) error {
	n.mu.Lock()
	pid, done, name := c.Pid, c.done, c.StopSignal
	n.mu.Unlock()
	if pid == 0 || done == nil {
		return nil
	}
	if n.paused(c) {
		// A frozen process gets no signal: thaw it so it can stop.
		_ = n.freeze(c.ID, false)
	}
	if timeout > 0 {
		sig, err := signals.Parse(name)
		if err != nil {
			sig = signals.Default
		}
		if err := syscall.Kill(pid, sig); err != nil {
			// Init is gone or going: wait a little, as for SIGKILL.
			timeout = min(timeout, 2*time.Second)
		}
		select {
		case <-done:
			return nil
		case <-time.After(timeout):
		}
		if n.log != nil {
			n.log.Info("container did not stop in time; killing it", "container", c.Name, "signal", signals.Name(sig), "timeout", timeout)
		}
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		return fmt.Errorf("container %s did not stop", c.Name)
	}
	return nil
}

// stopSignal picks the container's stop signal: the spec's (already
// checked), else the image's STOPSIGNAL, else SIGTERM. An image signal that
// cannot be read is noted and replaced by SIGTERM.
func stopSignal(spec, image string) (syscall.Signal, string) {
	if spec != "" {
		if sig, err := signals.Parse(spec); err == nil {
			return sig, ""
		}
	}
	if image != "" {
		sig, err := signals.Parse(image)
		if err == nil {
			return sig, ""
		}
		return signals.Default, fmt.Sprintf("the image's stop signal %q is not valid; SIGTERM stops it", image)
	}
	return signals.Default, ""
}

func joinNote(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

func (n *Native) Remove(ctx context.Context, id string, force bool) error {
	c, err := n.find(id)
	if err != nil {
		return err
	}
	if n.snapshot(c).Running() {
		if !force {
			return fmt.Errorf("container %s is running; stop it first", c.Name)
		}
		if err := n.kill(c, 0); err != nil {
			return err
		}
	}
	n.cleanup(c)
	return nil
}

func (n *Native) cleanup(c *native) {
	n.mu.Lock()
	delete(n.ctrs, c.ID)
	n.mu.Unlock()
	n.cg.remove(c.ID)
	_ = n.removeTree(c.dir)
}

// removeTree deletes a directory that containers wrote to. Files of other
// container users can only be removed inside the user namespace.
func (n *Native) removeTree(p string) error {
	err := removeTree(p)
	if err != nil && n.ids.Multi() {
		if err2 := n.ids.helper(helperRemove, p, 0, 5*time.Minute); err2 == nil {
			return nil
		}
	}
	return err
}

func (n *Native) Inspect(ctx context.Context, idOrName string) (Info, error) {
	c, err := n.find(idOrName)
	if err != nil {
		return Info{}, err
	}
	return n.snapshot(c), nil
}

func (n *Native) List(ctx context.Context, labels map[string]string, all bool) ([]Info, error) {
	n.mu.Lock()
	out := make([]Info, 0, len(n.ctrs))
	for _, c := range n.ctrs {
		if (all || c.State == "running" || c.State == StatePaused) && matchLabels(c.Labels, labels) {
			out = append(out, c.Info)
		}
	}
	n.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (n *Native) Logs(ctx context.Context, id string, tail int) ([]LogLine, error) {
	c, err := n.find(id)
	if err != nil {
		return nil, err
	}
	return readLogs(c.dir, tail)
}

func (n *Native) Wait(ctx context.Context, id string) (int, error) {
	c, err := n.find(id)
	if err != nil {
		return 0, err
	}
	n.mu.Lock()
	done := c.done
	n.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	return n.snapshot(c).ExitCode, nil
}

func (n *Native) Images(ctx context.Context) ([]ImageInfo, error) {
	list, err := n.images.List()
	if err != nil {
		return nil, err
	}
	out := make([]ImageInfo, 0, len(list))
	for _, img := range list {
		out = append(out, ImageInfo{ID: "sha256:" + img.ID, Tags: img.Refs, SizeMB: float64(n.images.DiskSize(img)) / (1 << 20), Created: img.Created,
			LastUsed: lastUsed(img), InUse: n.ImageInUse(img.ID)})
	}
	return out, nil
}

// ImageAllowed tells whether scope (a workspace) may use a local image
// without asking its registry (see oci/access.go).
func (n *Native) ImageAllowed(name, scope string) bool { return n.images.Allowed(name, scope) }

func (n *Native) RemoveImage(ctx context.Context, name string) error {
	_, err := n.images.Remove(name, n.ImageInUse)
	if errors.Is(err, oci.ErrNotFound) {
		return ErrNotFound
	}
	return err
}

func (n *Native) Dial(ctx context.Context, id string, port int) (net.Conn, error) {
	c, err := n.find(id)
	if err != nil {
		return nil, err
	}
	if !n.snapshot(c).Running() {
		return nil, fmt.Errorf("container %s is not running", c.Name)
	}
	if c.Spec.Network == NetworkHost {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	}
	return dialInside(c.dir, port)
}

// ImageInUse reports whether a container uses the image.
func (n *Native) ImageInUse(id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, c := range n.ctrs {
		if c.ImageID == id {
			return true
		}
	}
	return false
}

func (n *Native) find(idOrName string) (*native, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if c, ok := n.ctrs[idOrName]; ok {
		return c, nil
	}
	for _, c := range n.ctrs {
		if c.Name == idOrName || (len(idOrName) >= 6 && strings.HasPrefix(c.ID, idOrName)) {
			return c, nil
		}
	}
	return nil, ErrNotFound
}

func (n *Native) snapshot(c *native) Info {
	n.mu.Lock()
	defer n.mu.Unlock()
	return c.Info
}

func (n *Native) save(c *native) {
	n.mu.Lock()
	st := nativeState{Info: c.Info, Spec: c.Spec}
	if c.netAddrs.Address != "" {
		a := c.netAddrs
		st.Net = &a
	}
	raw, _ := json.MarshalIndent(st, "", "  ")
	n.mu.Unlock()
	tmp := filepath.Join(c.dir, "state.json.tmp")
	if os.WriteFile(tmp, raw, 0o600) == nil {
		_ = os.Rename(tmp, filepath.Join(c.dir, "state.json"))
	}
}

// adopt reloads containers from disk. Running ones whose init is still alive
// are watched again and get their ports back; the rest are marked exited.
func (n *Native) adopt() {
	entries, _ := os.ReadDir(filepath.Join(n.root, "run"))
	for _, e := range entries {
		dir := filepath.Join(n.root, "run", e.Name())
		raw, err := os.ReadFile(filepath.Join(dir, "state.json"))
		if err != nil {
			_ = n.removeTree(dir)
			continue
		}
		var st nativeState
		if json.Unmarshal(raw, &st) != nil || st.Info.ID != e.Name() {
			continue
		}
		c := &native{Info: st.Info, Spec: st.Spec, dir: dir}
		if st.Net != nil {
			c.netAddrs = *st.Net
		}
		n.ctrs[c.ID] = c
		if c.State != "running" && c.State != StatePaused {
			continue
		}
		if c.Pid > 0 && isInit(c.Pid, dir) {
			c.done = make(chan struct{})
			if !n.cg.restore(c.ID, c.Pid, c.Spec) && c.Spec.MemoryMB > 0 {
				n.log.Warn("container memory limit not restored", "container", c.Name)
			}
			if isNamed(c.Spec.Network) {
				if err := n.attachNetwork(c); err != nil {
					n.log.Warn("container network not restored", "container", c.Name, "err", err)
				}
			}
			n.publish(c)
			go n.watch(c)
			continue
		}
		n.exited(c, nil)
	}
}

// watch polls an adopted container (not our child, so no wait()).
func (n *Native) watch(c *native) {
	for {
		time.Sleep(time.Second)
		n.mu.Lock()
		pid := c.Pid
		n.mu.Unlock()
		if pid == 0 || !isInit(pid, c.dir) {
			n.exited(c, nil)
			return
		}
	}
}

func isInit(pid int, dir string) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	return err == nil && strings.Contains(string(b), InitArg) && strings.Contains(string(b), dir)
}

// publish forwards host ports to the container. In NetworkNone the
// connection is made by init inside the container's network and handed back
// over ctl.sock; in NetworkHost the container already listens on the host,
// so only differing port numbers need a forwarder.
func (n *Native) publish(c *native) {
	for _, p := range c.Spec.Ports {
		if c.Spec.Network == NetworkHost && (p.Host == p.Container || p.Host == 0) {
			continue
		}
		ip := p.HostIP
		if ip == "" {
			ip = "127.0.0.1"
		}
		l, err := net.Listen("tcp", net.JoinHostPort(ip, strconv.Itoa(p.Host)))
		if err != nil {
			n.log.Warn("publish port", "container", c.Name, "port", p.Host, "error", err)
			n.mu.Lock()
			c.Note = strings.TrimSpace(c.Note + fmt.Sprintf(" port %d could not be published: %v", p.Host, err))
			n.mu.Unlock()
			continue
		}
		n.mu.Lock()
		c.closers = append(c.closers, l)
		n.mu.Unlock()
		go n.forward(c, l, p.Container)
	}
}

func (n *Native) forward(c *native, l net.Listener, port int) {
	for {
		in, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer in.Close()
			var out net.Conn
			var err error
			if c.Spec.Network == NetworkHost {
				out, err = net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 5*time.Second)
			} else {
				out, err = dialInside(c.dir, port)
			}
			if err != nil {
				return
			}
			defer out.Close()
			pipe(in, out)
		}()
	}
}

// dialInside asks init for a connection to a port inside the container.
func dialInside(dir string, port int) (net.Conn, error) {
	fd, err := askFD(dir, fmt.Sprintf("dial tcp %d\n", port))
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), "conn")
	defer f.Close()
	return net.FileConn(f)
}

func pipe(a, b net.Conn) {
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if tc, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = tc.CloseWrite()
		}
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	<-done
	<-done
}

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// removeTree deletes a container directory, including directories the
// workload made read-only.
func removeTree(p string) error {
	_ = filepath.WalkDir(p, func(q string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(q, 0o700)
		}
		return nil
	})
	return os.RemoveAll(p)
}

// lowerDirs builds overlay's lowerdir. Layers of the store share a parent,
// so they are given relative to it.
func lowerDirs(dirs []string) (lower, base string) {
	if len(dirs) == 0 {
		return "", ""
	}
	base = filepath.Dir(filepath.Dir(dirs[0]))
	rel := make([]string, len(dirs))
	for i, d := range dirs {
		r, err := filepath.Rel(base, d)
		if err != nil || strings.HasPrefix(r, "..") || filepath.Dir(filepath.Dir(d)) != base {
			return strings.Join(dirs, ":"), ""
		}
		rel[i] = r
	}
	return strings.Join(rel, ":"), base
}

func lastUsed(img oci.Image) *time.Time {
	if img.LastUsed.IsZero() {
		return nil
	}
	t := img.LastUsed
	return &t
}

// TagImage gives an image another name for a workspace (scope).
func (n *Native) TagImage(src, dst, scope string) error { return n.images.Tag(src, dst, scope) }
