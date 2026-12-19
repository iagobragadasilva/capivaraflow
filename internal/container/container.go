// Package container runs containers for capivaraflow. Engine is what the rest of
// capivaraflow uses; the built-in engine (Linux namespaces, overlayfs, cgroups v2,
// images pulled by internal/oci) needs no Docker, root or other software, and
// a Docker engine is available as an alternative.
package container

import (
	"capivaraflow/internal/domain"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"capivaraflow/internal/oci"
)

// Labels capivaraflow puts on its containers.
const (
	LabelManaged   = "io.capivaraflow.managed"
	LabelWorkspace = "io.capivaraflow.workspace"
	LabelWorkflow  = "io.capivaraflow.workflow"
	LabelSpec      = "io.capivaraflow.spec"
	LabelRole      = "io.capivaraflow.role"
	// LabelLimits holds the memory and CPU limits a container was made
	// with ("256/0.5"); they can change while it runs.
	LabelLimits = "io.capivaraflow.limits"
)

// Network modes.
const (
	// NetworkNone isolates the container: only loopback, no outbound access;
	// published ports are forwarded in by capivaraflow.
	NetworkNone = "none"
	// NetworkHost shares the host's network: outbound access works and the
	// container listens directly on host ports.
	NetworkHost = "host"
	// BuildNetwork is the private network image builds run on.
	BuildNetwork = "capivaraflow-build"
	// Any other value names a private network: containers on it reach each
	// other by name, and the internet through the server, without sharing
	// the server's own ports.
)

// DefaultStopTimeout is how long a stop waits for the workload to exit after
// its stop signal when neither the caller nor the container says (Docker's
// default too).
const DefaultStopTimeout = 10 * time.Second

// stopTimeout resolves Stop's timeout: negative means the container's own.
func stopTimeout(timeout time.Duration, s Spec) time.Duration {
	if timeout >= 0 {
		return timeout
	}
	if s.StopTimeout > 0 {
		return time.Duration(s.StopTimeout) * time.Second
	}
	return DefaultStopTimeout
}

// ExecSpec is a command to run in a running container.
type ExecSpec struct {
	Cmd     []string
	Env     map[string]string
	WorkDir string
	// User: the container's by default; "root", a name or uid[:gid].
	User   string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// TTY gives the command a terminal of its own, as a shell needs: what it
	// writes, errors included, comes out of Stdout, and keys typed into Stdin
	// reach it as they are (Ctrl-C, arrows). Rows and Cols are the terminal's
	// first size; each {rows, cols} sent on Resize changes it.
	TTY        bool
	Rows, Cols uint16
	Resize     <-chan [2]uint16
}

// Execer runs commands in running containers. It returns the exit code.
type Execer interface {
	Exec(ctx context.Context, id string, e ExecSpec) (int, error)
}

// WorkspaceNetwork is the private network of a workspace's applications
// and jobs.
func WorkspaceNetwork(workspaceID string) string {
	id := strings.ReplaceAll(workspaceID, "-", "")
	if len(id) > 20 {
		id = id[len(id)-20:] // ids start with a timestamp; the end is unique
	}
	return "ws-" + id
}

// NetworkFor maps an application's or job's network setting to the
// container's: private is the workspace's network, isolated none.
func NetworkFor(setting, workspaceID string) string {
	switch setting {
	case "host":
		return NetworkHost
	case "isolated", "none":
		return NetworkNone
	case "", "default", "private":
		return WorkspaceNetwork(workspaceID)
	}
	return WorkspaceNetwork(workspaceID) + "-" + setting
}

// SystemWorkspace is the workspace of the instance's administrators
// (domain.SystemWorkspaceID).
const SystemWorkspace = "system"

// HostAccess refuses, for a container of an ordinary workspace, what reaches
// the server itself: a server folder mounted in it (the container's root is
// the capi local user there, so it reads capivaraflow's own database and every other
// workspace's files) and the server's network (capivaraflow's API and every port
// on 127.0.0.1). Only the system workspace, whose members administer the
// server, runs such containers. Containers capivaraflow starts for itself (image
// builds) carry no workspace.
func (s Spec) HostAccess() error {
	ws := s.Labels[LabelWorkspace]
	if ws == "" || ws == SystemWorkspace {
		return nil
	}
	if s.Network == NetworkHost {
		return errors.New("the server's own network is only for the system workspace; use the private network")
	}
	for _, m := range s.Mounts {
		if strings.HasPrefix(m.Source, "/") {
			return fmt.Errorf("a server folder (%s) can only be mounted in the system workspace; use a volume name", m.Source)
		}
	}
	return nil
}

// ErrNotFound means no such container.
var ErrNotFound = errors.New("container not found")

// ErrUnsupported means the engine cannot run on this host.
var ErrUnsupported = errors.New("containers are not supported on this host")

// Auth is a registry login.
type Auth = oci.Auth

// Port publishes a container port on the host.
type Port struct {
	HostIP    string `json:"hostIp,omitempty"` // default 127.0.0.1 for "none"; listen address
	Host      int    `json:"host"`
	Container int    `json:"container"`
}

// Mount binds a host path into the container.
type Mount struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"readOnly,omitempty"`
}

// Tmpfs is a folder in memory.
type Tmpfs struct {
	Target string `json:"target"`
	SizeMB int64  `json:"sizeMb,omitempty"` // 0: 64 MB
}

// TmpfsDefaultMB is a tmpfs's size when none is given.
const TmpfsDefaultMB = 64

// Spec describes a container to run.
type Spec struct {
	Name       string            `json:"name"`
	Image      string            `json:"image"`
	Entrypoint []string          `json:"entrypoint,omitempty"`
	Cmd        []string          `json:"cmd,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	WorkDir    string            `json:"workDir,omitempty"`
	User       string            `json:"user,omitempty"`
	Hostname   string            `json:"hostname,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
	Network    string            `json:"network,omitempty"`
	// Aliases are more names other containers of the network find it by
	// (an application's name for each of its copies).
	Aliases  []string `json:"aliases,omitempty"`
	Ports    []Port   `json:"ports,omitempty"`
	Mounts   []Mount  `json:"mounts,omitempty"`
	MemoryMB int64    `json:"memoryMb,omitempty"`
	CPUs     float64  `json:"cpus,omitempty"`
	Pids     int64    `json:"pids,omitempty"`
	// Files are written into the container before it starts (absolute paths).
	Files map[string][]byte `json:"-"`
	// FileModes are the permissions of Files (default 0644).
	FileModes map[string]uint32 `json:"-"`
	// AutoRemove deletes the container when it exits.
	AutoRemove bool `json:"autoRemove,omitempty"`
	// LogMaxSizeMB and LogMaxFiles bound the output the built-in engine
	// keeps: the log is rotated at LogMaxSizeMB and at most LogMaxFiles
	// files are kept (zero: 10 MB and 3 files). Docker uses its daemon's
	// log settings.
	LogMaxSizeMB int64 `json:"logMaxSizeMb,omitempty"`
	LogMaxFiles  int   `json:"logMaxFiles,omitempty"`
	// StopSignal is sent to the workload to stop it ("SIGQUIT", "QUIT" or
	// "3"); empty uses the image's STOPSIGNAL, else SIGTERM.
	StopSignal string `json:"stopSignal,omitempty"`
	// StopTimeout is how long Stop with a negative timeout waits for the
	// workload before killing it, in seconds (0: DefaultStopTimeout).
	StopTimeout int `json:"stopTimeout,omitempty"`
	// ReadOnly makes the container's own files read-only: only volumes and
	// Tmpfs can be written.
	ReadOnly bool `json:"readOnly,omitempty"`
	// Tmpfs are folders in memory (counted in the memory limit), empty at
	// every start.
	Tmpfs []Tmpfs `json:"tmpfs,omitempty"`
	// DNS replaces the name servers the container asks (addresses); names
	// of the network's other containers are then not answered.
	DNS []string `json:"dns,omitempty"`
	// Hosts are more lines of /etc/hosts: a name and its address.
	Hosts map[string]string `json:"hosts,omitempty"`
	// Helpers are more containers in the same pod: the same network,
	// hostname and view of processes, each with its own image and files
	// (the built-in engine only).
	Helpers []Helper `json:"helpers,omitempty"`

	// rootfs runs the container on these layers and configuration instead
	// of a named image (image builds).
	rootfs *oci.Image
}

// Info is a container's current state.
type Info struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Image      string            `json:"image"`
	ImageID    string            `json:"imageId,omitempty"`
	State      string            `json:"state"` // created | running | exited
	ExitCode   int               `json:"exitCode"`
	Pid        int               `json:"pid,omitempty"`
	CreatedAt  time.Time         `json:"createdAt"`
	StartedAt  *time.Time        `json:"startedAt,omitempty"`
	FinishedAt *time.Time        `json:"finishedAt,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
	Ports      []Port            `json:"ports,omitempty"`
	Network    string            `json:"network,omitempty"`
	IP         string            `json:"ip,omitempty"` // on a named network
	Engine     string            `json:"engine"`
	// Limited says whether memory/CPU limits are enforced (cgroups).
	Limited bool   `json:"limited"`
	Note    string `json:"note,omitempty"`
	// StopSignal is the signal Stop sends first ("SIGTERM", "SIGQUIT"…).
	StopSignal string `json:"stopSignal,omitempty"`
}

// Running reports whether the container runs.
func (i Info) Running() bool { return i.State == "running" }

// LogLine is one line a container wrote.
type LogLine struct {
	Time   time.Time `json:"time"`
	Stream string    `json:"stream"` // stdout | stderr
	Text   string    `json:"text"`
}

// Result of a run-to-completion container.
type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// Progress reports long steps (image downloads).
type Progress func(format string, args ...any)

// Engine runs containers.
type Engine interface {
	// Name is "built-in" or "docker".
	Name() string
	EnsureImage(ctx context.Context, image string, auth Auth, always bool, progress Progress) error
	// Run creates and starts a container.
	Run(ctx context.Context, s Spec) (Info, error)
	// RunOnce runs a container to completion and removes it.
	RunOnce(ctx context.Context, s Spec) (Result, error)
	Start(ctx context.Context, id string) error
	// Stop sends the container's stop signal, waits up to timeout for it to
	// exit, then kills it. A negative timeout uses the container's own
	// (Spec.StopTimeout, else DefaultStopTimeout); zero kills at once.
	Stop(ctx context.Context, id string, timeout time.Duration) error
	Remove(ctx context.Context, id string, force bool) error
	Inspect(ctx context.Context, idOrName string) (Info, error)
	List(ctx context.Context, labels map[string]string, all bool) ([]Info, error)
	Logs(ctx context.Context, id string, tail int) ([]LogLine, error)
	Wait(ctx context.Context, id string) (int, error)
	// Dial connects to a TCP port inside a running container.
	Dial(ctx context.Context, id string, port int) (net.Conn, error)
	Images(ctx context.Context) ([]ImageInfo, error)
	RemoveImage(ctx context.Context, name string) error
}

// ImageInfo describes a local image.
type ImageInfo struct {
	ID      string    `json:"id"`
	Tags    []string  `json:"tags"`
	SizeMB  float64   `json:"sizeMb"`
	Created time.Time `json:"created"`
	// LastUsed is when a container last started from the image (or when it
	// was stored); the built-in engine only.
	LastUsed *time.Time `json:"lastUsed,omitempty"`
	// InUse says a container (running or not) was made from it.
	InUse bool `json:"inUse,omitempty"`
}

// ImageAllowed tells whether a workspace (scope) may use an image that is
// already on the server. The built-in engine remembers who pulled each
// private image and who built each local one; engines that keep no such
// record (Docker, whose daemon shares every image) allow everything.
func ImageAllowed(eng Engine, name, scope string) bool {
	a, ok := eng.(interface{ ImageAllowed(name, scope string) bool })
	return !ok || a.ImageAllowed(name, scope)
}

// VisibleImages keeps the images, and of each the names, scope may use.
// An image with no name is kept only when the engine allows its id.
func VisibleImages(eng Engine, list []ImageInfo, scope string) []ImageInfo {
	out := make([]ImageInfo, 0, len(list))
	for _, img := range list {
		if len(img.Tags) == 0 {
			if ImageAllowed(eng, img.ID, scope) {
				out = append(out, img)
			}
			continue
		}
		var tags []string
		for _, t := range img.Tags {
			if ImageAllowed(eng, t, scope) {
				tags = append(tags, t)
			}
		}
		if len(tags) > 0 {
			img.Tags = tags
			out = append(out, img)
		}
	}
	return out
}

// SplitLogs separates the streams of a run.
func SplitLogs(lines []LogLine) (stdout, stderr string) {
	var o, e []byte
	for _, l := range lines {
		if l.Stream == "stderr" {
			e = append(append(e, l.Text...), '\n')
		} else {
			o = append(append(o, l.Text...), '\n')
		}
	}
	return string(o), string(e)
}

func matchLabels(have, want map[string]string) bool {
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}

// VolumeInfo describes a named volume: a directory kept across containers.
type VolumeInfo struct {
	Name    string    `json:"name"`
	SizeMB  float64   `json:"sizeMb"` // -1 when the engine cannot tell
	Created time.Time `json:"created"`
}

// ErrVolumeInUse means a container still mounts the volume.
var ErrVolumeInUse = errors.New("a container still uses this volume")

// VolumeFiles is implemented by engines whose volumes capivaraflow can read, so
// apps can show files that jobs wrote.
type VolumeFiles interface {
	// OpenVolumeFile opens a file inside a named volume; the path cannot
	// leave the volume, also through links.
	OpenVolumeFile(name, path string) (*os.File, error)
}

// VolumeRoots is implemented by engines whose volume files capivaraflow can
// list, write and delete (the built-in engine; Docker keeps its volumes in
// the daemon, out of reach).
type VolumeRoots interface {
	// OpenVolumeRoot opens a named volume; create makes it when missing.
	// ErrNotFound when it does not exist and create is false.
	OpenVolumeRoot(name string, create bool) (*os.Root, error)
}

// VolumeStore is implemented by engines that keep named volumes.
type VolumeStore interface {
	Volumes(ctx context.Context) ([]VolumeInfo, error)
	RemoveVolume(ctx context.Context, name string) error
}

// Controller is what an engine can do to a running container past
// stopping it: send it a signal, freeze and thaw its processes, and change
// its memory and CPU limits while it runs. Both engines have it.
type Controller interface {
	// Signal sends sig ("SIGHUP", "HUP" or "1") to the workload.
	Signal(ctx context.Context, id, sig string) error
	// Pause freezes every process of the container; Resume thaws them.
	Pause(ctx context.Context, id string) error
	Resume(ctx context.Context, id string) error
	// SetLimits changes memory (MB) and CPUs while it runs; 0 removes one.
	SetLimits(ctx context.Context, id string, memoryMB int64, cpus float64) error
}

// StatePaused is the state of a frozen container.
const StatePaused = "paused"

// ErrNotRunning is a control of a container that is not running.
var ErrNotRunning = errors.New("the container is not running")

// Helper is one more container of a pod (Spec.Helpers). Once: it runs to the
// end before the main container starts, and must end with exit code 0.
// Otherwise it runs beside the main container, and its end ends the pod.
type Helper struct {
	Name   string            `json:"name"`
	Image  string            `json:"image"`
	Cmd    []string          `json:"cmd,omitempty"`
	Env    map[string]string `json:"env,omitempty"`
	Mounts []Mount           `json:"mounts,omitempty"`
	Once   bool              `json:"once,omitempty"`
}

// ErrNoHelpers: the engine cannot run helper containers.
var ErrNoHelpers = errors.New("helper containers need the built-in engine")

// HelpersOf turns a pod's helpers as stored into the engine's.
func HelpersOf(hs []domain.Helper) []Helper {
	var out []Helper
	for _, h := range hs {
		e := Helper{Name: h.Name, Image: h.Image, Cmd: h.Command, Env: h.Env, Once: h.Once}
		for _, v := range h.Volumes {
			e.Mounts = append(e.Mounts, Mount{Source: v.Source, Target: v.Target, ReadOnly: v.ReadOnly})
		}
		out = append(out, e)
	}
	return out
}
