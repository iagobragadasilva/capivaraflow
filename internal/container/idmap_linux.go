package container

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"capivaraflow/internal/oci"
)

// idMap is how users inside containers map to users on the server.
//
// With a range of subordinate IDs (/etc/subuid, /etc/subgid) and the
// newuidmap/newgidmap helpers, root inside a container is the capi local user
// and container users 1..N are the range, as rootless Podman does: images
// that switch users (apt's _apt, postgres, nginx) work. Without them only
// root exists inside containers.
type idMap struct {
	uid, gid           int
	subUID, subGID     idRange
	newuidmap, newgidm string
}

type idRange struct{ start, count int }

// Multi reports whether containers get a full range of users.
func (m *idMap) Multi() bool { return m != nil && m.newuidmap != "" }

// detectIDMap finds the subordinate ranges and helpers, or explains why
// containers get a single user.
func detectIDMap() (*idMap, string) {
	m := &idMap{uid: os.Getuid(), gid: os.Getgid()}
	name := strconv.Itoa(m.uid)
	if u, err := user.LookupId(name); err == nil {
		name = u.Username
	}
	var err error
	if m.subUID, err = subRange("/etc/subuid", name, m.uid); err != nil {
		return m, err.Error()
	}
	if m.subGID, err = subRange("/etc/subgid", name, m.gid); err != nil {
		return m, err.Error()
	}
	uidmap, err1 := exec.LookPath("newuidmap")
	gidmap, err2 := exec.LookPath("newgidmap")
	if err1 != nil || err2 != nil {
		return m, "newuidmap/newgidmap are not installed (package uidmap)"
	}
	if noNewPrivs() {
		return m, "capivaraflow runs with no_new_privs (systemd NoNewPrivileges=yes), which keeps newuidmap from working"
	}
	m.newuidmap, m.newgidm = uidmap, gidmap
	return m, ""
}

// noNewPrivs reports whether setuid programs are powerless for capivaraflow.
func noNewPrivs() bool {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return false
	}
	for _, l := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(l, "NoNewPrivs:"); ok {
			return strings.TrimSpace(v) == "1"
		}
	}
	return false
}

// subRange reads the first range of a user in /etc/subuid or /etc/subgid.
func subRange(file, name string, id int) (idRange, error) {
	f, err := os.Open(file)
	if err != nil {
		return idRange{}, fmt.Errorf("%s: %w", file, err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		parts := strings.Split(strings.TrimSpace(sc.Text()), ":")
		if len(parts) != 3 || (parts[0] != name && parts[0] != strconv.Itoa(id)) {
			continue
		}
		start, err1 := strconv.Atoi(parts[1])
		count, err2 := strconv.Atoi(parts[2])
		if err1 == nil && err2 == nil && count > 0 {
			return idRange{start, count}, nil
		}
	}
	return idRange{}, fmt.Errorf("no range for %s in %s", name, file)
}

// Size is how many users exist inside containers.
func (m *idMap) Size() int {
	if !m.Multi() {
		return 1
	}
	return 1 + min(m.subUID.count, m.subGID.count)
}

// apply maps users for a process started in a new user namespace without
// mappings. It runs before the process is let go.
func (m *idMap) apply(pid int) error {
	n := strconv.Itoa(min(m.subUID.count, m.subGID.count))
	p := strconv.Itoa(pid)
	if out, err := exec.Command(m.newuidmap, p, "0", strconv.Itoa(m.uid), "1", "1", strconv.Itoa(m.subUID.start), n).CombinedOutput(); err != nil {
		return fmt.Errorf("newuidmap: %v: %s", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.Command(m.newgidm, p, "0", strconv.Itoa(m.gid), "1", "1", strconv.Itoa(m.subGID.start), n).CombinedOutput(); err != nil {
		return fmt.Errorf("newgidmap: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// sysProcAttr sets up the user namespace of a container or helper. With a
// range the mappings are applied after start (see apply); otherwise the
// capi local user is root and nobody else exists.
func (m *idMap) sysProcAttr(flags uintptr) *syscall.SysProcAttr {
	a := &syscall.SysProcAttr{Cloneflags: flags | syscall.CLONE_NEWUSER}
	if !m.Multi() {
		a.UidMappings = []syscall.SysProcIDMap{{ContainerID: 0, HostID: m.uid, Size: 1}}
		a.GidMappings = []syscall.SysProcIDMap{{ContainerID: 0, HostID: m.gid, Size: 1}}
		a.GidMappingsEnableSetgroups = false
	}
	return a
}

// helper runs capivaraflow's init in a helper mode inside a user namespace with
// the containers' mappings, where root may touch files of every container
// user (removing them, setting owners). The helper waits on fd 3 until
// the mappings are in place.
func (m *idMap) helper(mode, arg string, flags uintptr, timeout time.Duration) error {
	return m.helperIn(mode, arg, flags, timeout, nil)
}

// helperIn is helper with stdin.
func (m *idMap) helperIn(mode, arg string, flags uintptr, timeout time.Duration, stdin io.Reader) error {
	return m.helperIO(mode, arg, flags, timeout, stdin, io.Discard)
}

// helperIO is helper with stdin and with what it writes going to stdout.
func (m *idMap) helperIO(mode, arg string, flags uintptr, timeout time.Duration, stdin io.Reader, stdout io.Writer) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	gateR, gateW, err := os.Pipe()
	if err != nil {
		return err
	}
	defer gateR.Close()
	cmd := exec.Command(self, InitArg, mode+arg)
	cmd.SysProcAttr = m.sysProcAttr(flags)
	cmd.ExtraFiles = []*os.File{gateR}
	var stderr strings.Builder
	cmd.Stdout, cmd.Stderr, cmd.Stdin = stdout, &stderr, stdin
	if err := cmd.Start(); err != nil {
		gateW.Close()
		return err
	}
	if m.Multi() {
		if err := m.apply(cmd.Process.Pid); err != nil {
			gateW.Close()
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return err
		}
	}
	_, _ = gateW.Write([]byte{1})
	gateW.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			if msg := strings.TrimSpace(stderr.String()); msg != "" {
				return errors.New(msg)
			}
		}
		return err
	case <-time.After(timeout):
		_ = cmd.Process.Kill()
		return fmt.Errorf("%s timed out", strings.TrimSuffix(mode, ":"))
	}
}

// Helper modes of init (the argument after InitArg).
const (
	helperProbe  = "probe:mounts"
	helperIDs    = "probe:ids"
	helperRemove = "rm:"
	helperUnpack = "unpack:"
	helperChown  = "chown:"
	helperPack   = "pack:"
)

// probeIDs checks, inside the namespace, that a container user other than
// root really exists.
func probeIDs() error {
	if err := syscall.Setresgid(1, 1, 1); err != nil {
		return fmt.Errorf("setgid: %w", err)
	}
	if err := syscall.Setresuid(1, 1, 1); err != nil {
		return fmt.Errorf("setuid: %w", err)
	}
	return nil
}

// unpackLayer (helper mode, inside the namespace) unpacks the layer r
// (stdin) into the first directory of arg, one per line, the others being
// the layers below it. Root of the namespace keeps every file's owner.
func unpackLayer(arg string, r io.Reader) error {
	dirs := strings.Split(arg, "\n")
	for _, d := range dirs {
		if !filepath.IsAbs(d) {
			return fmt.Errorf("not an absolute path: %q", d)
		}
	}
	return oci.ApplyDiff(dirs[0], r, "", true, dirs[1:])
}

// removeAll deletes a tree inside the namespace, where root may change and
// remove what other container users created.
func removeAll(p string) error {
	if !filepath.IsAbs(p) {
		return fmt.Errorf("not an absolute path: %s", p)
	}
	_ = filepath.Walk(p, func(q string, fi os.FileInfo, err error) error {
		if err == nil && fi.IsDir() {
			_ = os.Chmod(q, 0o700)
		}
		return nil
	})
	return os.RemoveAll(p)
}

// waitGate blocks until the engine has mapped users (fd 3).
// mappedEnv tells an init run again by regainCaps that users are mapped.
const mappedEnv = "CAPIVARAFLOW_INIT_MAPPED"

// remapped reports (once) whether this init was run again after mapping.
func remapped() bool {
	if os.Getenv(mappedEnv) != "1" {
		return false
	}
	os.Unsetenv(mappedEnv)
	return true
}

// regainCaps runs init again when it has no capabilities. With a range of
// users, the engine writes the mappings after init started (newuidmap needs
// its pid), so init ran execve as an unmapped user and the kernel cleared its
// capabilities; now that it is root of the namespace, execve gives them back.
// runc avoids this by pausing the child before it execs, in C; a Go program
// cannot run code between fork and exec, so init execs itself once instead.
func regainCaps() error {
	if hasCaps() {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return syscall.Exec(exe, os.Args, append(os.Environ(), mappedEnv+"=1"))
}

// hasCaps reports whether this process has any effective capability.
func hasCaps() bool {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return true
	}
	for _, l := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(l, "CapEff:"); ok {
			return strings.Trim(strings.TrimSpace(v), "0") != ""
		}
	}
	return true
}

func waitGate() {
	if gate := os.NewFile(3, "gate"); gate != nil {
		b := make([]byte, 1)
		_, _ = gate.Read(b)
		gate.Close()
	}
}
