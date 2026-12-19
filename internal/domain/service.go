package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Service is a long-running workload capivaraflow keeps in its desired state, a
// simplified Kubernetes Deployment plus Service: N replicas of an image,
// restarted when they fail, replaced one by one when the spec changes, and
// reachable on stable ports that capivaraflow balances across the replicas.
type Service struct {
	ID string `json:"id"`
	// Kind is KindPod for a single pod; empty is a deployment.
	Kind        string `json:"kind,omitempty"`
	WorkspaceID string `json:"workspaceId"`
	ProjectID   string `json:"projectId"`
	WorkflowID  string `json:"workflowId,omitempty"` // the workflow that last applied it
	Name        string `json:"name"`
	Image       string `json:"image"`
	// Registry names the registry connection to pull Image with; empty
	// picks the workspace's connection for the image's registry, if any.
	Registry string            `json:"registry,omitempty"`
	Command  []string          `json:"command,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	Ports    []ServicePort     `json:"ports,omitempty"`
	Volumes  []ServiceVolume   `json:"volumes,omitempty"`
	// Network: "default" is the workspace's network (internet, other pods
	// by name), another name one of its networks, "none" no network and
	// "host" the server's (system workspace only).
	Network  string  `json:"network"`
	Replicas int     `json:"replicas"`
	MemoryMB int64   `json:"memoryMb,omitempty"`
	CPUs     float64 `json:"cpus,omitempty"`
	Restart  string  `json:"restart"` // always | on-failure | never
	Stopped  bool    `json:"stopped"`
	// Strategy: rolling (new replicas before old ones go) or recreate (the
	// old ones go first).
	Strategy string `json:"strategy,omitempty"`
	// Health says how to tell that a replica works; nil checks that its first
	// port accepts connections (or only that it keeps running, without ports).
	Health *ServiceHealth `json:"health,omitempty"`
	// RestartedAt forces a rolling restart when changed.
	RestartedAt *time.Time `json:"restartedAt,omitempty"`
	CreatedBy   string     `json:"createdBy,omitempty"`
	CreatedAt   time.Time  `json:"createdAt"`
	UpdatedAt   time.Time  `json:"updatedAt"`
	// SecretEnv are variables whose values come from connections, read
	// when a replica starts; Files are written into each replica (see
	// config.go). Neither ever holds a secret value.
	SecretEnv map[string]SecretRef `json:"secretEnv,omitempty"`
	Files     []ConfigFile         `json:"files,omitempty"`
	// Lifecycle: stop signal, grace period and log rotation of the replicas.
	Lifecycle
	// Runtime: entrypoint, user, folder, read-only files, tmpfs, DNS, hosts.
	Runtime
	// Helpers are more containers of each pod (helpers.go).
	Helpers []Helper `json:"helpers,omitempty"`
	// RolloutPolicy: when a rolling update has failed and whether it goes
	// back (see revision.go).
	RolloutPolicy
	// Revision is the number of the current revision (set by the store).
	Revision int `json:"revision,omitempty"`
}

// ServicePort publishes a container port on a stable server port.
type ServicePort struct {
	Port   int    `json:"port,omitempty"`   // on the server (0: none, reached through routes)
	Target int    `json:"target"`           // in the containers
	Public bool   `json:"public,omitempty"` // listen on all interfaces, not only 127.0.0.1
	Name   string `json:"name,omitempty"`
}

// ServiceHealth holds an application's checks, like a Kubernetes pod's
// probes: Startup gates the other two until it passes once, Readiness
// decides which replicas take traffic, and Liveness restarts a replica that
// stopped working. Path and Port are the older one-check form, a readiness
// check: Normalize moves them into Readiness.
type ServiceHealth struct {
	Path      string `json:"path,omitempty"`
	Port      int    `json:"port,omitempty"`
	Startup   *Probe `json:"startup,omitempty"`
	Readiness *Probe `json:"readiness,omitempty"`
	Liveness  *Probe `json:"liveness,omitempty"`
}

// ServiceVolume keeps data across replicas and updates.
type ServiceVolume struct {
	Source   string `json:"source"` // volume name or absolute server path
	Target   string `json:"target"`
	ReadOnly bool   `json:"readOnly,omitempty"`
}

// ServiceStatus is the observed state.
type ServiceStatus struct {
	Desired   int               `json:"desired"`
	Ready     int               `json:"ready"`
	Updating  bool              `json:"updating"`
	Restarts  int               `json:"restarts"`
	LastError string            `json:"lastError,omitempty"`
	Replicas  []ServiceReplica  `json:"replicas"`
	Endpoints []ServiceEndpoint `json:"endpoints"`
	// HealthRestarts counts the restarts failed liveness or startup checks
	// caused (also counted in Restarts).
	HealthRestarts int `json:"healthRestarts,omitempty"`
	// Rollout is the state of the current revision's rollout.
	Rollout *RolloutStatus `json:"rollout,omitempty"`
}

// ServiceReplica is one container of a service.
type ServiceReplica struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	State     string     `json:"state"`
	Current   bool       `json:"current"` // runs the latest spec
	Ready     bool       `json:"ready"`   // running for a while and passing its health check
	ExitCode  int        `json:"exitCode"`
	StartedAt *time.Time `json:"startedAt,omitempty"`
	// Check is what the health checks say about a running replica:
	// starting (its startup check has not passed yet), unready, unhealthy
	// (failed its liveness or startup check, being restarted) or empty.
	Check string `json:"check,omitempty"`
}

// ServiceEndpoint is where a service port listens.
type ServiceEndpoint struct {
	Address string `json:"address"`
	Target  int    `json:"target"`
	Error   string `json:"error,omitempty"`
}

var serviceNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Normalize fills defaults and validates.
func (s *Service) Normalize() error {
	s.Name = strings.ToLower(strings.TrimSpace(s.Name))
	if !serviceNameRe.MatchString(s.Name) {
		return Invalid("name", "use lowercase letters, digits and dashes (like web or api-v2)")
	}
	if s.Image = strings.TrimSpace(s.Image); s.Image == "" {
		return Invalid("image", "set the image, e.g. nginx:1.27-alpine")
	}
	s.Registry = strings.TrimSpace(s.Registry)
	var err error
	if s.Network, err = NormalizeNetwork(s.Network); err != nil {
		return err
	}
	if s.Restart == "" {
		s.Restart = "always"
	}
	if s.Restart != "always" && s.Restart != "on-failure" && s.Restart != "never" {
		return Invalid("restart", "use always, on-failure or never")
	}
	switch s.Kind {
	case KindPod:
		if s.Replicas != 1 {
			return Invalid("replicas", "a pod is one copy; use a deployment for more")
		}
		if s.Strategy != "" {
			return Invalid("strategy", "a pod has no update strategy; use a deployment")
		}
	case "":
		if s.Restart != "always" {
			return Invalid("restart", "a deployment's pods always restart; use a pod or a job for one that ends")
		}
		if s.Strategy != "" && s.Strategy != StrategyRolling && s.Strategy != StrategyRecreate {
			return Invalid("strategy", "use rolling or recreate")
		}
		if s.Strategy == StrategyRolling {
			s.Strategy = ""
		}
	default:
		return Invalid("kind", "pod or deployment")
	}
	if s.Replicas < 0 || s.Replicas > 50 {
		return Invalid("replicas", "between 0 and 50")
	}
	if s.Network == NetworkHost && s.Replicas > 1 && len(s.Ports) > 0 {
		return Invalid("replicas", "with the server network every replica would listen on the same port; use the private network to run several")
	}
	seen, seenTarget := map[int]bool{}, map[int]bool{}
	for _, p := range s.Ports {
		if p.Port < 0 || p.Port > 65535 || p.Target < 1 || p.Target > 65535 {
			return Invalid("ports", "ports go from 1 to 65535")
		}
		if p.Port == 0 {
			if seenTarget[p.Target] {
				return Invalid("ports", fmt.Sprintf("port %d is listed twice", p.Target))
			}
			seenTarget[p.Target] = true
			continue
		}
		if seen[p.Port] {
			return Invalid("ports", fmt.Sprintf("port %d is listed twice", p.Port))
		}
		if s.Network == NetworkHost && p.Port == p.Target {
			return Invalid("ports", fmt.Sprintf("with the server network the container already listens on %d; publish a different server port or use the private network", p.Port))
		}
		seen[p.Port] = true
	}
	if h := s.Health; h != nil {
		first := 0
		if len(s.Ports) > 0 {
			first = s.Ports[0].Target
		}
		if err := h.normalize(first); err != nil {
			return err
		}
		if h.Startup == nil && h.Readiness == nil && h.Liveness == nil {
			s.Health = nil
		}
	}
	if err := s.Runtime.normalize(); err != nil {
		return err
	}
	if s.Helpers, err = normalizeHelpers(s.WorkspaceID, s.Network, s.Helpers); err != nil {
		return err
	}
	if err := s.Lifecycle.normalize(); err != nil {
		return err
	}
	if err := s.RolloutPolicy.normalize(); err != nil {
		return err
	}
	for _, v := range s.Volumes {
		if v.Source == "" || !strings.HasPrefix(v.Target, "/") {
			return Invalid("volumes", "each volume needs a source and an absolute path in the container")
		}
	}
	if err := hostAccess(s.WorkspaceID, s.Network, s.Volumes); err != nil {
		return err
	}
	if err := normalizeConfig(s.Env, s.SecretEnv, s.Files); err != nil {
		return err
	}
	return nil
}

// SpecHash identifies what the containers run; a change means a rolling update.
func (s Service) SpecHash() string {
	b, _ := json.Marshal(struct {
		Image       string
		Command     []string
		Env         map[string]string
		Targets     []int
		Volumes     []ServiceVolume
		Network     string
		RestartedAt *time.Time
		// NetGen 2: private became the workspace's network (internet,
		// names), so containers made before move to it. 3: memory and CPU
		// limits left the hash (they change on running copies).
		NetGen int
		// The stop and log settings are fixed when a container is made;
		// omitted when empty so older replicas keep their hash.
		StopSignal   string `json:",omitempty"`
		StopTimeout  int    `json:",omitempty"`
		LogMaxSizeMB int64  `json:",omitempty"`
		LogMaxFiles  int    `json:",omitempty"`
		// How it runs: omitted when nothing is set.
		Runtime *Runtime `json:",omitempty"`
		Helpers []Helper `json:",omitempty"`
	}{s.Image, s.Command, s.Env, targets(s.Ports), s.Volumes, s.Network, s.RestartedAt, 3,
		s.StopSignal, s.StopTimeoutSec, s.LogMaxSizeMB, s.LogMaxFiles, runtimeOrNil(s.Runtime), s.Helpers})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

func targets(ps []ServicePort) []int {
	out := make([]int, len(ps))
	for i, p := range ps {
		out[i] = p.Target
	}
	return out
}

// SameDesired reports whether applying b over a changes nothing.
func (s Service) SameDesired(b Service) bool {
	ja, _ := json.Marshal(desiredView(s))
	jb, _ := json.Marshal(desiredView(b))
	return string(ja) == string(jb) && configKey(s.SecretEnv, s.Files) == configKey(b.SecretEnv, b.Files)
}

func desiredView(s Service) any {
	// Registry is how the image is pulled, not what the copies run: it is
	// left out of the spec hash so changing it replaces no copy.
	return struct {
		Hash     string
		Ports    []ServicePort
		Replicas int
		Restart  string
		Stopped  bool
		Health   *ServiceHealth
		Rollout  RolloutPolicy
		Registry string `json:",omitempty"`
		Limits   string
	}{s.SpecHash(), s.Ports, s.Replicas, s.Restart, s.Stopped, s.Health, s.RolloutPolicy, s.Registry, s.LimitsKey()}
}

// hostAccess refuses, outside the system workspace, what reaches the server
// itself: its folders (a container's root is the capi local user there, so it
// would read capivaraflow's database and other workspaces' files) and its network
// (capivaraflow's own API and every port on 127.0.0.1). An empty workspace is a
// definition not yet placed in one.
func hostAccess(workspaceID, network string, vols []ServiceVolume) error {
	if workspaceID == "" || workspaceID == SystemWorkspaceID {
		return nil
	}
	if network == NetworkHost {
		return Invalid("network", "the server's own network is only for the system workspace; use default")
	}
	for _, v := range vols {
		if strings.HasPrefix(v.Source, "/") {
			return Invalid("volumes", "a server folder ("+v.Source+") can only be mounted in the system workspace; give the volume a name instead")
		}
	}
	return nil
}

// Kinds of workload kept in the services table.
const KindPod = "pod"

// Update strategies of a deployment.
const (
	StrategyRolling  = "rolling"
	StrategyRecreate = "recreate"
)

// Network settings of a pod, deployment or job.
const (
	NetworkDefault = "default"
	NetworkNone    = "none"
	NetworkHost    = "host"
)

var networkNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

// NormalizeNetwork checks a network setting: default (also empty or
// "private"), none (also "isolated"), host, or a network's name.
func NormalizeNetwork(n string) (string, error) {
	switch n = strings.ToLower(strings.TrimSpace(n)); n {
	case "", NetworkDefault, "private":
		return NetworkDefault, nil
	case NetworkNone, "isolated":
		return NetworkNone, nil
	case NetworkHost:
		return n, nil
	}
	if !networkNameRe.MatchString(n) {
		return "", Invalid("network", "default, none, or the name of a network of the workspace")
	}
	return n, nil
}

// VolumeDisk is the engine's name for a workspace's volume: the
// workspace's key and the volume's name, so two workspaces' volumes of the
// same name never meet (container.WorkspaceNetwork gives the same key).
func VolumeDisk(workspaceID, name string) string {
	id := strings.ReplaceAll(workspaceID, "-", "")
	if len(id) > 20 {
		id = id[len(id)-20:]
	}
	return "ws-" + id + "_" + name
}

// LimitsKey is the memory and CPU limits as a container's label keeps them
// ("256/0.5"; "0/0" without limits).
func (s Service) LimitsKey() string {
	return strconv.FormatInt(s.MemoryMB, 10) + "/" + strconv.FormatFloat(s.CPUs, 'f', -1, 64)
}
