package infra

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"capivaraflow/internal/container"
	"capivaraflow/internal/domain"
	"capivaraflow/internal/infra/resource"
	"capivaraflow/internal/runconfig"
	"capivaraflow/internal/store"
)

// Pods and deployments are kept by the orchestrator, one row each in the
// services table (a pod is one with Kind pod and one replica). A
// deployment's pods are its replicas; each pod and deployment with ports
// has a service of the same name, the name other pods reach it by.

type podKind struct{ m *Manager }
type deploymentKind struct{ m *Manager }
type serviceKind struct{ m *Manager }

// workloads lists the workspace's pods or deployments.
func (m *Manager) workloads(ctx context.Context, ws, kind string) ([]domain.Service, error) {
	if m.Orch == nil {
		return nil, nil
	}
	all, err := m.Orch.List(ctx, ws, "")
	if err != nil {
		return nil, err
	}
	out := all[:0]
	for _, s := range all {
		if workloadKind(s) == kind {
			out = append(out, s)
		}
	}
	return out, nil
}

func workloadKind(s domain.Service) string {
	if s.Kind == domain.KindPod {
		return "pod"
	}
	return "deployment"
}

// workload finds a pod or deployment by name.
func (m *Manager) workload(ctx context.Context, ws, kind, name string) (domain.Service, error) {
	if m.Orch == nil {
		return domain.Service{}, ErrUnavailable
	}
	s, err := m.Orch.Get(ctx, ws, name)
	if err != nil || workloadKind(s) != kind {
		return domain.Service{}, fmt.Errorf("%w: %s %q", domain.ErrNotFound, kind, name)
	}
	return s, nil
}

func (k deploymentKind) list(ctx context.Context, ws string) ([]resource.Object, error) {
	return k.m.workloadObjects(ctx, ws, "deployment")
}

func (k deploymentKind) get(ctx context.Context, ws, name string) (resource.Object, error) {
	s, err := k.m.workload(ctx, ws, "deployment", name)
	if err != nil {
		return resource.Object{}, err
	}
	return k.m.workloadObject(ctx, s, nil), nil
}

func (k deploymentKind) save(ctx context.Context, ws string, obj resource.Object, cur *resource.Object, opt Opts) error {
	return k.m.saveWorkload(ctx, ws, "", obj, cur, opt)
}

func (k deploymentKind) remove(ctx context.Context, ws string, obj resource.Object, opt Opts) error {
	return k.m.removeWorkload(ctx, ws, obj.Name)
}

func (k deploymentKind) act(ctx context.Context, ws string, obj *resource.Object, action string, args map[string]any, opt Opts) (any, error) {
	return k.m.workloadAction(ctx, ws, "deployment", obj, action, args, opt)
}

// Pods: the workspace's own pods, then every deployment's.
func (k podKind) list(ctx context.Context, ws string) ([]resource.Object, error) {
	own, err := k.m.workloadObjects(ctx, ws, "pod")
	if err != nil {
		return nil, err
	}
	deps, err := k.m.workloads(ctx, ws, "deployment")
	if err != nil {
		return nil, err
	}
	for _, d := range deps {
		own = append(own, k.m.replicaPods(ctx, d)...)
	}
	return own, nil
}

func (k podKind) get(ctx context.Context, ws, name string) (resource.Object, error) {
	if s, err := k.m.workload(ctx, ws, "pod", name); err == nil {
		return k.m.workloadObject(ctx, s, nil), nil
	} else if errors.Is(err, ErrUnavailable) {
		return resource.Object{}, err
	}
	deps, err := k.m.workloads(ctx, ws, "deployment")
	if err != nil {
		return resource.Object{}, err
	}
	for _, d := range deps {
		for _, p := range k.m.replicaPods(ctx, d) {
			if p.Name == name {
				return p, nil
			}
		}
	}
	return resource.Object{}, fmt.Errorf("%w: pod %q", domain.ErrNotFound, name)
}

func (k podKind) save(ctx context.Context, ws string, obj resource.Object, cur *resource.Object, opt Opts) error {
	if cur != nil && cur.Meta != nil && cur.Meta.Owner != "" {
		return domain.Invalid("name", fmt.Sprintf("pod %s belongs to %s; change the deployment", obj.Name, cur.Meta.Owner))
	}
	return k.m.saveWorkload(ctx, ws, domain.KindPod, obj, cur, opt)
}

// remove deletes a pod; a deployment's pod is stopped, and the deployment
// starts another in its place.
func (k podKind) remove(ctx context.Context, ws string, obj resource.Object, opt Opts) error {
	if obj.Meta != nil && obj.Meta.Owner != "" {
		_, dep, _ := strings.Cut(obj.Meta.Owner, "/")
		return k.m.Orch.RemoveReplica(ctx, ws, dep, obj.Name)
	}
	return k.m.removeWorkload(ctx, ws, obj.Name)
}

func (k podKind) act(ctx context.Context, ws string, obj *resource.Object, action string, args map[string]any, opt Opts) (any, error) {
	if obj.Meta != nil && obj.Meta.Owner != "" {
		// A deployment's pod: actions on its one container.
		_, dep, _ := strings.Cut(obj.Meta.Owner, "/")
		switch action {
		case "restart", "stop", "start", "rollback":
			return nil, domain.Invalid("action", fmt.Sprintf("pod %s belongs to %s: %s the deployment, or delete this pod to have it replaced", obj.Name, obj.Meta.Owner, action))
		}
		if args == nil {
			args = map[string]any{}
		}
		args["pod"] = obj.Name
		depObj := &resource.Object{Kind: "deployment", Name: dep}
		return k.m.workloadAction(ctx, ws, "deployment", depObj, action, args, opt)
	}
	return k.m.workloadAction(ctx, ws, "pod", obj, action, args, opt)
}

func (m *Manager) workloadObjects(ctx context.Context, ws, kind string) ([]resource.Object, error) {
	list, err := m.workloads(ctx, ws, kind)
	if err != nil {
		return nil, err
	}
	vols := m.volumeNames(ctx, ws)
	out := make([]resource.Object, 0, len(list))
	for _, s := range list {
		out = append(out, m.workloadObject(ctx, s, vols))
	}
	return out, nil
}

// replicaPods are a deployment's replicas as pods.
func (m *Manager) replicaPods(ctx context.Context, d domain.Service) []resource.Object {
	st := m.Orch.Status(d)
	out := make([]resource.Object, 0, len(st.Replicas))
	for _, r := range st.Replicas {
		state, reason := resource.StateProgressing, ""
		switch {
		case r.Ready && r.Current:
			state = resource.StateReady
		case r.State == "exited":
			state, reason = resource.StateFailed, "Exited"
		case r.Check != "":
			reason = strings.ToUpper(r.Check[:1]) + r.Check[1:]
		case !r.Current:
			reason = "OldVersion"
		}
		summary := r.State
		if r.Ready {
			summary = "ready"
		}
		o := resource.Object{Kind: "pod", Name: r.Name, Project: m.ProjectName(ctx, d.WorkspaceID, d.ProjectID),
			Spec:   map[string]any{"image": d.Image},
			Status: &resource.Status{State: state, Reason: reason, Summary: summary, Details: r},
			Meta:   &resource.Meta{Owner: "deployment/" + d.Name, CreatedAt: d.CreatedAt, UpdatedAt: d.UpdatedAt}}
		if r.StartedAt != nil {
			o.Meta.CreatedAt = *r.StartedAt
		}
		out = append(out, o)
	}
	return out
}

// volumeNames maps the workspace's volume folders to their names.
func (m *Manager) volumeNames(ctx context.Context, ws string) map[string]string {
	out := map[string]string{}
	list, err := m.Store.InfraResources(ctx, ws, "volume")
	if err != nil {
		return out
	}
	for _, v := range list {
		out[v.Ref] = v.Name
	}
	return out
}

// workloadObject turns a stored pod or deployment into its object, with
// its status.
func (m *Manager) workloadObject(ctx context.Context, s domain.Service, vols map[string]string) resource.Object {
	if vols == nil {
		vols = m.volumeNames(ctx, s.WorkspaceID)
	}
	o := resource.Object{Kind: workloadKind(s), Name: s.Name, Project: m.ProjectName(ctx, s.WorkspaceID, s.ProjectID),
		Spec: resource.EncodeSpec(workloadSpec(s, vols)),
		Meta: &resource.Meta{CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt, CreatedBy: s.CreatedBy}}
	st := m.Orch.Status(s)
	o.Status = workloadStatus(s, st)
	return o
}

// workloadSpec is the spec of a pod or deployment as its file shows it.
func workloadSpec(s domain.Service, vols map[string]string) any {
	var spec any
	c := containerOut(s.Image, s.Registry, s.Command, s.Env, s.SecretEnv, s.Files, s.Volumes, s.Network, s.MemoryMB, s.CPUs, s.Lifecycle, vols)
	c.Runtime, c.Helpers = s.Runtime, helpersOut(s.Helpers, vols)
	sv := resource.Serving{Health: healthOut(s.Health)}
	for _, p := range s.Ports {
		sv.Ports = append(sv.Ports, resource.Port{Port: p.Target, Name: p.Name})
	}
	if s.Kind == domain.KindPod {
		ps := resource.PodSpec{Container: c, Serving: sv, Stopped: s.Stopped}
		if s.Restart != "always" {
			ps.Restart = s.Restart
		}
		spec = ps
	} else {
		r := s.Replicas
		ds := resource.DeploymentSpec{Container: c, Serving: sv, Replicas: &r, Stopped: s.Stopped, Strategy: s.Strategy,
			ProgressDeadlineSec: s.ProgressDeadlineSec, AutoRollback: s.AutoRollback}
		spec = ds
	}
	return spec
}

// workloadStatus says what a pod or deployment is doing.
func workloadStatus(s domain.Service, st domain.ServiceStatus) *resource.Status {
	out := &resource.Status{Summary: fmt.Sprintf("%d/%d ready", st.Ready, st.Desired), Details: st}
	failed := st.Rollout != nil && (st.Rollout.State == "failed" || st.Rollout.State == "rolled-back")
	switch {
	case s.Stopped || st.Desired == 0:
		out.State, out.Summary = resource.StateStopped, "stopped"
		if !s.Stopped {
			out.Summary = "0 replicas"
		}
	case failed:
		out.State, out.Reason = resource.StateFailed, "RolloutFailed"
		out.Message = st.Rollout.Reason
		if st.Rollout.State == "rolled-back" {
			out.Reason = "RolledBack"
			out.Message = fmt.Sprintf("the update failed (%s) and went back to version %d", st.Rollout.Reason, st.Rollout.RestoredFrom)
		}
	case st.Ready >= st.Desired && !st.Updating:
		out.State = resource.StateReady
	case st.LastError != "":
		out.State, out.Reason, out.Message = resource.StateFailed, errorReason(st.LastError), st.LastError
		if st.Ready > 0 {
			out.State = resource.StateProgressing
		}
	default:
		out.State = resource.StateProgressing
		out.Reason = "Starting"
		if st.Ready > 0 {
			out.Reason = "Updating"
		}
	}
	// A pod that will not be started again (restart never, or on-failure
	// after a clean end) has ended: stopped when it ended well, failed
	// otherwise. It is not "starting" forever.
	if s.Kind == domain.KindPod && !s.Stopped && s.Restart != "" && s.Restart != "always" && len(st.Replicas) > 0 && st.Ready == 0 {
		r := st.Replicas[0]
		if r.State == "exited" && (s.Restart == "never" || r.ExitCode == 0) {
			out.Summary = fmt.Sprintf("ended (exit %d)", r.ExitCode)
			out.Reason, out.Message = "Completed", ""
			out.State = resource.StateStopped
			if r.ExitCode != 0 {
				out.State, out.Reason = resource.StateFailed, "Ended"
				out.Message = fmt.Sprintf("it ended with exit code %d and is not started again (restart: %s)", r.ExitCode, s.Restart)
			}
			return out
		}
	}
	paused, live := 0, 0
	for _, r := range st.Replicas {
		switch r.State {
		case container.StatePaused:
			paused++
			live++
		case "running":
			live++
		}
	}
	if paused > 0 && out.State != resource.StateStopped && out.State != resource.StateFailed {
		out.Summary = fmt.Sprintf("%d/%d ready, %d paused", st.Ready, st.Desired, paused)
		// Paused is the state only when every running pod is: the others
		// can still be entered, signalled or paused.
		if paused == live {
			out.State, out.Reason = resource.StateProgressing, "Paused"
			out.Message = "its pods are paused: resume them to go on"
		}
	}
	if s.Kind == domain.KindPod && out.State == resource.StateStopped && len(st.Replicas) > 0 {
		r := st.Replicas[0]
		if r.State == "exited" {
			out.Summary = fmt.Sprintf("ended (exit %d)", r.ExitCode)
		}
	}
	return out
}

// errorReason turns an error into a short code a list shows.
func errorReason(msg string) string {
	l := strings.ToLower(msg)
	switch {
	case strings.Contains(l, "pull") || strings.Contains(l, "manifest") || strings.Contains(l, "image"):
		return "ImageError"
	case strings.Contains(l, "secret") || strings.Contains(l, "config"):
		return "ConfigError"
	case strings.Contains(l, "quota") || strings.Contains(l, "limit"):
		return "QuotaExceeded"
	case strings.Contains(l, "exit") || strings.Contains(l, "crash"):
		return "CrashLoop"
	}
	return "Error"
}

// containerOut is the container part of a spec.
func containerOut(image, registry string, cmd []string, env map[string]string, secretEnv map[string]domain.SecretRef, files []domain.ConfigFile,
	vols []domain.ServiceVolume, network string, mem int64, cpus float64, lc domain.Lifecycle, volNames map[string]string) resource.Container {
	c := resource.Container{Image: image, Registry: registry, Command: cmd, MemoryMB: mem, CPUs: cpus,
		StopSignal: lc.StopSignal, StopTimeoutSec: lc.StopTimeoutSec, LogMaxSizeMB: lc.LogMaxSizeMB, LogMaxFiles: lc.LogMaxFiles}
	if network != domain.NetworkDefault {
		c.Network = network
	}
	if len(env)+len(secretEnv) > 0 {
		c.Env = map[string]resource.EnvVar{}
		for k, v := range env {
			c.Env[k] = resource.EnvVar{Value: v}
		}
		for k, r := range secretEnv {
			c.Env[k] = resource.EnvVar{Secret: r.Secret, Config: r.Config, Key: r.Key}
		}
	}
	for _, f := range files {
		c.Files = append(c.Files, resource.File{Path: f.Path, Content: f.Content, Secret: f.Secret, Config: f.Config, Key: f.Key, Mode: f.Mode})
	}
	c.Volumes = mountsOut(vols, volNames)
	return c
}

func healthOut(h *domain.ServiceHealth) *resource.Health {
	if h == nil {
		return nil
	}
	return &resource.Health{Startup: probeOut(h.Startup), Readiness: probeOut(h.Readiness), Liveness: probeOut(h.Liveness)}
}

func probeOut(p *domain.Probe) *resource.Probe {
	if p == nil {
		return nil
	}
	return &resource.Probe{Type: p.Type, Path: p.Path, Port: p.Port, Command: p.Command, InitialDelaySec: p.InitialDelaySec,
		PeriodSec: p.PeriodSec, TimeoutSec: p.TimeoutSec, FailureThreshold: p.FailureThreshold}
}

func probeIn(p *resource.Probe) *domain.Probe {
	if p == nil {
		return nil
	}
	return &domain.Probe{Type: p.Type, Path: p.Path, Port: p.Port, Command: p.Command, InitialDelaySec: p.InitialDelaySec,
		PeriodSec: p.PeriodSec, TimeoutSec: p.TimeoutSec, FailureThreshold: p.FailureThreshold}
}

// containerIn is what a container part becomes: the variables, files and
// mounts as the engine side keeps them. Volumes and networks must exist.
type containerParts struct {
	env       map[string]string
	secretEnv map[string]domain.SecretRef
	files     []domain.ConfigFile
	vols      []domain.ServiceVolume
	network   string
	lifecycle domain.Lifecycle
	helpers   []domain.Helper
}

// mountsIn checks the volumes a container mounts and turns their names into
// the engine's.
func (m *Manager) mountsIn(ctx context.Context, ws string, list []resource.Mount) ([]domain.ServiceVolume, error) {
	var out []domain.ServiceVolume
	for _, v := range list {
		if v.Path == "" || !strings.HasPrefix(v.Path, "/") {
			return nil, domain.Invalid("volumes", fmt.Sprintf("%s: mount it at an absolute path, like data:/var/lib/data", v.String()))
		}
		if v.HostPath != "" {
			if v.Volume != "" {
				return nil, domain.Invalid("volumes", "a mount is a volume or a server folder, not both")
			}
			out = append(out, domain.ServiceVolume{Source: v.HostPath, Target: v.Path, ReadOnly: v.ReadOnly})
			continue
		}
		r, err := m.Store.InfraResource(ctx, ws, "volume", v.Volume)
		if _, ok := planned(ctx, "volume", v.Volume); ok && errors.Is(err, domain.ErrNotFound) {
			r, err = store.InfraResource{Ref: v.Volume}, nil // the dry run would have made it
		}
		if errors.Is(err, domain.ErrNotFound) {
			return nil, domain.Invalid("volumes", fmt.Sprintf("there is no volume %q; create it first (capi infra volume create %s)", v.Volume, v.Volume))
		}
		if err != nil {
			return nil, err
		}
		out = append(out, domain.ServiceVolume{Source: r.Ref, Target: v.Path, ReadOnly: v.ReadOnly})
	}
	return out, nil
}

// mountsOut names the volumes a container mounts the way people wrote them.
func mountsOut(vols []domain.ServiceVolume, volNames map[string]string) []resource.Mount {
	var out []resource.Mount
	for _, v := range vols {
		mt := resource.Mount{Path: v.Target, ReadOnly: v.ReadOnly}
		if filepath.IsAbs(v.Source) {
			mt.HostPath = v.Source
		} else if n, ok := volNames[v.Source]; ok {
			mt.Volume = n
		} else {
			mt.Volume = v.Source
		}
		out = append(out, mt)
	}
	return out
}

// helpersOut is a pod's helpers as the catalog shows them.
func helpersOut(hs []domain.Helper, volNames map[string]string) []resource.Helper {
	var out []resource.Helper
	for _, h := range hs {
		out = append(out, resource.Helper{Name: h.Name, Image: h.Image, Command: h.Command, Env: h.Env, Volumes: mountsOut(h.Volumes, volNames), Once: h.Once})
	}
	return out
}

func (m *Manager) containerIn(ctx context.Context, ws string, c resource.Container) (containerParts, error) {
	p := containerParts{network: c.Network,
		lifecycle: domain.Lifecycle{StopSignal: c.StopSignal, StopTimeoutSec: c.StopTimeoutSec, LogMaxSizeMB: c.LogMaxSizeMB, LogMaxFiles: c.LogMaxFiles}}
	for k, v := range c.Env {
		switch {
		case v.Secret != "" || v.Config != "":
			if p.secretEnv == nil {
				p.secretEnv = map[string]domain.SecretRef{}
			}
			p.secretEnv[k] = domain.SecretRef{Secret: v.Secret, Config: v.Config, Key: v.Key}
		case v.Key != "":
			return p, domain.Invalid("env", fmt.Sprintf("%s: a key needs a secret or a config", k))
		default:
			if p.env == nil {
				p.env = map[string]string{}
			}
			p.env[k] = v.Value
		}
	}
	for _, f := range c.Files {
		p.files = append(p.files, domain.ConfigFile{Path: f.Path, Content: f.Content, Secret: f.Secret, Config: f.Config, Key: f.Key, Mode: f.Mode})
	}
	var err error
	if p.vols, err = m.mountsIn(ctx, ws, c.Volumes); err != nil {
		return p, err
	}
	for _, h := range c.Helpers {
		vols, err := m.mountsIn(ctx, ws, h.Volumes)
		if err != nil {
			return p, err
		}
		p.helpers = append(p.helpers, domain.Helper{Name: h.Name, Image: h.Image, Command: h.Command, Env: h.Env, Volumes: vols, Once: h.Once})
	}
	n, err := domain.NormalizeNetwork(c.Network)
	if err != nil {
		return p, err
	}
	p.network = n
	if n != domain.NetworkDefault && n != domain.NetworkNone && n != domain.NetworkHost {
		_, err := m.Store.InfraResource(ctx, ws, "network", n)
		if errors.Is(err, domain.ErrNotFound) && isPlanned(ctx, "network", n) {
			err = nil // the dry run would have made it
		}
		if errors.Is(err, domain.ErrNotFound) {
			return p, domain.Invalid("network", fmt.Sprintf("there is no network %q; create it first (capi infra network create %s)", n, n))
		} else if err != nil {
			return p, err
		}
	}
	return p, nil
}

func kindWord(kind string) string {
	if kind == domain.KindPod {
		return "pod"
	}
	return "deployment"
}

// saveWorkload stores a pod (kind pod) or deployment (kind "").
func (m *Manager) saveWorkload(ctx context.Context, ws, kind string, obj resource.Object, cur *resource.Object, opt Opts) error {
	if m.Orch == nil {
		return ErrUnavailable
	}
	other := "pod"
	if kind == domain.KindPod {
		other = "deployment"
	}
	if cur == nil {
		if _, err := m.workload(ctx, ws, other, obj.Name); err == nil {
			return fmt.Errorf("%w: a %s is already named %q (pods and deployments share their names, which are also their services')", domain.ErrConflict, other, obj.Name)
		}
		if _, _, ok := m.labelService(ctx, ws, obj.Name); ok {
			return fmt.Errorf("%w: a service is already named %q, and a %s's service takes its name", domain.ErrConflict, obj.Name, kindWord(kind))
		}
	}
	svc := domain.Service{WorkspaceID: ws, Name: obj.Name, Kind: kind, CreatedBy: opt.UserID}
	var c resource.Container
	var sv resource.Serving
	if kind == domain.KindPod {
		var ps resource.PodSpec
		if err := resource.DecodeSpec(obj, &ps); err != nil {
			return err
		}
		c, sv = ps.Container, ps.Serving
		svc.Replicas, svc.Restart, svc.Stopped = 1, ps.Restart, ps.Stopped
	} else {
		var ds resource.DeploymentSpec
		if err := resource.DecodeSpec(obj, &ds); err != nil {
			return err
		}
		c, sv = ds.Container, ds.Serving
		svc.Replicas = 1
		if ds.Replicas != nil {
			svc.Replicas = *ds.Replicas
		}
		svc.Stopped, svc.Strategy, svc.ProgressDeadlineSec, svc.AutoRollback = ds.Stopped, ds.Strategy, ds.ProgressDeadlineSec, ds.AutoRollback
	}
	parts, err := m.containerIn(ctx, ws, c)
	if err != nil {
		return err
	}
	svc.Image, svc.Registry, svc.Command, svc.MemoryMB, svc.CPUs = c.Image, c.Registry, c.Command, c.MemoryMB, c.CPUs
	svc.Env, svc.SecretEnv, svc.Files, svc.Volumes, svc.Network, svc.Lifecycle = parts.env, parts.secretEnv, parts.files, parts.vols, parts.network, parts.lifecycle
	svc.Runtime, svc.Helpers = c.Runtime, parts.helpers
	for _, p := range sv.Ports {
		svc.Ports = append(svc.Ports, domain.ServicePort{Target: p.Port, Name: p.Name})
	}
	if h := sv.Health; h != nil {
		svc.Health = &domain.ServiceHealth{Startup: probeIn(h.Startup), Readiness: probeIn(h.Readiness), Liveness: probeIn(h.Liveness)}
	}
	if svc.ProjectID, err = m.ProjectRef(ctx, ws, obj.Project); err != nil {
		return err
	}
	ctx = withSource(ctx, domain.RevisionAPI, opt.UserID)
	if opt.DryRun {
		return m.checkService(ctx, svc)
	}
	_, _, err = m.SaveService(ctx, svc)
	return err
}

// checkService checks a pod or deployment without saving it.
func (m *Manager) checkService(ctx context.Context, svc domain.Service) error {
	var before []string
	if cur, err := m.Orch.Get(ctx, svc.WorkspaceID, svc.Name); err == nil {
		before = cur.Secrets()
	}
	if err := svc.Normalize(); err != nil {
		return err
	}
	if err := m.checkSecrets(ctx, svc.WorkspaceID, before, svc.Secrets(), runconfig.Of(svc)); err != nil {
		return err
	}
	return m.checkRegistry(ctx, svc.WorkspaceID, svc.Image, svc.Registry)
}

// removeWorkload deletes a pod or deployment and the routes to it are left
// pointing nowhere (a route check says so).
func (m *Manager) removeWorkload(ctx context.Context, ws, name string) error {
	if m.Orch == nil {
		return ErrUnavailable
	}
	_, err := m.Orch.Remove(ctx, ws, name)
	return err
}

// workloadAction does a pod's or deployment's action.
func (m *Manager) workloadAction(ctx context.Context, ws, kind string, obj *resource.Object, action string, args map[string]any, opt Opts) (any, error) {
	s, err := m.workload(ctx, ws, kind, obj.Name)
	if err != nil {
		return nil, err
	}
	switch action {
	case "restart":
		if s.Stopped {
			return nil, fmt.Errorf("%w: %s %q is stopped: start it instead", domain.ErrConflict, kind, s.Name)
		}
		if s.Replicas == 0 && kind == "deployment" {
			return nil, fmt.Errorf("%w: %s %q has 0 replicas: edit replicas to run it", domain.ErrConflict, kind, s.Name)
		}
		if opt.DryRun {
			return done(*resource.KindOf(kind), *obj, ActUpdated, nil, opt), nil
		}
		info := domain.RevisionInfo{Source: domain.RevisionAPI, Actor: opt.UserID, Reason: "restart"}
		if _, err := m.Orch.Restart(domain.WithRevisionInfo(ctx, info), ws, s.Name); err != nil {
			return nil, err
		}
		return map[string]any{"message": fmt.Sprintf("%s %q is restarting: its pods are replaced", kind, s.Name)}, nil
	case "stop", "start":
		if action == "start" && !s.Stopped {
			if s.Replicas == 0 && kind == "deployment" {
				return nil, fmt.Errorf("%w: %s %q has 0 replicas: edit replicas to run it", domain.ErrConflict, kind, s.Name)
			}
			return nil, fmt.Errorf("%w: %s %q is already running", domain.ErrConflict, kind, s.Name)
		}
		if action == "stop" && s.Stopped {
			return nil, fmt.Errorf("%w: %s %q is already stopped", domain.ErrConflict, kind, s.Name)
		}
		return m.Edit(ctx, ws, kind, s.Name, resource.Object{Spec: map[string]any{"stopped": action == "stop"}}, opt)
	case "logs":
		lines, err := m.WorkloadLogs(ctx, s, argString(args, "pod"), argInt(args, "tail"))
		if err != nil {
			return nil, err
		}
		return lines, nil
	case "exec":
		return m.execIn(ctx, s, argString(args, "pod"), argStrings(args, "command"))
	case "request":
		return m.Request(ctx, ws, s.Name, argInt(args, "port"), argString(args, "method"), argString(args, "path"), argString(args, "body"))
	case "events":
		return m.ObjectEvents(ctx, ws, domain.EventKindApplication, s.Name, domain.InfraEventQuery{Limit: 50})
	case "revisions":
		return m.revisionList(ctx, ws, s)
	case "rollback":
		if opt.DryRun {
			return done(*resource.KindOf(kind), *obj, ActUpdated, nil, opt), nil
		}
		ctx = withSource(ctx, domain.RevisionAPI, opt.UserID)
		out, rev, err := m.Rollback(ctx, ws, s.Name, argInt(args, "revision"))
		if err != nil {
			return nil, err
		}
		return map[string]any{"message": fmt.Sprintf("deployment %q goes back to version %d (now version %d)", out.Name, rev.Number, out.Revision)}, nil
	case "pause", "resume", "signal":
		return m.controlPods(ctx, kind, s, action, argString(args, "pod"), argString(args, "signal"), opt)
	case "shell", "port-forward":
		return nil, domain.Invalid("action", action+" needs a live connection: use the CLI (capi "+kind+" "+action+") or the web interface")
	}
	return nil, domain.Invalid("action", "unknown action "+action)
}

func argStrings(args map[string]any, k string) []string {
	switch v := args[k].(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, e := range v {
			out = append(out, fmt.Sprint(e))
		}
		return out
	case string:
		if v == "" {
			return nil
		}
		return []string{"sh", "-c", v}
	}
	return nil
}

// LogLine is one line of a pod's output.
type LogLine struct {
	Pod    string    `json:"pod"`
	Time   time.Time `json:"time"`
	Stream string    `json:"stream,omitempty"`
	Text   string    `json:"text"`
}

// WorkloadLogs returns the last lines of a pod's or deployment's pods (of
// one pod when pod is set), oldest first.
func (m *Manager) WorkloadLogs(ctx context.Context, s domain.Service, pod string, tail int) ([]LogLine, error) {
	if tail <= 0 {
		tail = 200
	}
	ctrs, err := m.podContainers(ctx, s, pod)
	if err != nil {
		return nil, err
	}
	var out []LogLine
	for _, c := range ctrs {
		lines, err := m.Engine.Logs(ctx, c.ID, tail)
		if err != nil {
			continue
		}
		for _, l := range lines {
			out = append(out, LogLine{Pod: c.Name, Time: l.Time, Stream: l.Stream, Text: l.Text})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	if len(out) > tail {
		out = out[len(out)-tail:]
	}
	if out == nil {
		out = []LogLine{}
	}
	return out, nil
}

// podContainers lists the containers of a pod or deployment (one pod's
// when pod is set), newest first.
func (m *Manager) podContainers(ctx context.Context, s domain.Service, pod string) ([]container.Info, error) {
	if m.Engine == nil {
		return nil, ErrUnavailable
	}
	list, err := m.Engine.List(ctx, map[string]string{"io.capivaraflow.service": s.ID}, true)
	if err != nil {
		return nil, err
	}
	if pod == "" {
		return list, nil
	}
	for _, c := range list {
		if c.Name == pod {
			return []container.Info{c}, nil
		}
	}
	return nil, fmt.Errorf("%w: %s has no pod %q", domain.ErrNotFound, s.Name, pod)
}

// PodContainer is the container a terminal, an exec or a copy reaches: the
// named pod's, or the first ready one's.
func (m *Manager) PodContainer(ctx context.Context, ws, kind, name, pod string) (string, error) {
	if kind == "pod" && pod == "" {
		if o, err := (podKind{m}).get(ctx, ws, name); err == nil && o.Meta != nil && o.Meta.Owner != "" {
			_, dep, _ := strings.Cut(o.Meta.Owner, "/")
			kind, name, pod = "deployment", dep, o.Name
		}
	}
	s, err := m.workload(ctx, ws, kind, name)
	if err != nil {
		return "", err
	}
	if pod != "" {
		ctrs, err := m.podContainers(ctx, s, pod)
		if err != nil {
			return "", err
		}
		return ctrs[0].ID, nil
	}
	st := m.Orch.Status(s)
	for _, r := range st.Replicas {
		if r.Ready {
			return r.ID, nil
		}
	}
	for _, r := range st.Replicas {
		if r.State == "running" {
			return r.ID, nil
		}
	}
	return "", domain.Invalid("pod", fmt.Sprintf("%s %s has no running pod", kind, name))
}

// ExecResult is what a command run in a pod printed.
type ExecResult struct {
	Pod      string `json:"pod"`
	ExitCode int    `json:"exitCode"`
	Output   string `json:"output"`
}

func (m *Manager) execIn(ctx context.Context, s domain.Service, pod string, cmd []string) (ExecResult, error) {
	if len(cmd) == 0 {
		return ExecResult{}, domain.Invalid("command", "say what to run")
	}
	ex, ok := m.Engine.(container.Execer)
	if !ok {
		return ExecResult{}, domain.Invalid("command", "this server's engine cannot run commands in containers")
	}
	id, err := m.PodContainer(ctx, s.WorkspaceID, workloadKind(s), s.Name, pod)
	if err != nil {
		return ExecResult{}, err
	}
	var buf limitedBuffer
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	code, err := ex.Exec(ctx, id, container.ExecSpec{Cmd: cmd, Stdout: &buf, Stderr: &buf})
	if err != nil {
		return ExecResult{}, err
	}
	return ExecResult{Pod: pod, ExitCode: code, Output: buf.String()}, nil
}

// limitedBuffer keeps the first 256 KiB written. Standard output and
// error are copied into it at the same time, so writes are locked; it
// has no ReadFrom, so io.Copy goes through Write and its limit.
type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := 256<<10 - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *limitedBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

// Dial connects to a port of a pod's or deployment's pods, the way its
// service does (port 0: the first).
func (m *Manager) Dial(ctx context.Context, ws, name string, port int) (net.Conn, error) {
	if m.Orch == nil {
		return nil, ErrUnavailable
	}
	s, err := m.Orch.Get(ctx, ws, name)
	if err != nil {
		if _, spec, ok := m.labelService(ctx, ws, name); ok {
			if port == 0 && len(spec.Ports) > 0 {
				port = spec.Ports[0].Port
			}
			return m.DialService(ctx, ws, name, port)
		}
		return nil, fmt.Errorf("%w: service %q", domain.ErrNotFound, name)
	}
	if port == 0 {
		if len(s.Ports) == 0 {
			return nil, domain.Invalid("port", fmt.Sprintf("%s has no ports; say which one", name))
		}
		port = s.Ports[0].Target
	}
	return m.Orch.DialService(ctx, ws, name, port)
}

// RequestResult is the answer to a request sent from inside.
type RequestResult struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
	// Truncated: the body was longer than what is shown.
	Truncated bool `json:"truncated,omitempty"`
}

// Request sends an HTTP request to a pod's or deployment's service from
// inside capivaraflow and returns the answer (the first 64 KiB of the body).
func (m *Manager) Request(ctx context.Context, ws, name string, port int, method, path, body string) (RequestResult, error) {
	if method == "" {
		method = http.MethodGet
	}
	if path == "" {
		path = "/"
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return m.Dial(ctx, ws, name, port) },
		DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	cl := &http.Client{Transport: tr, Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, strings.ToUpper(method), "http://"+name+path, strings.NewReader(body))
	if err != nil {
		return RequestResult{}, domain.Invalid("path", err.Error())
	}
	resp, err := cl.Do(req)
	if err != nil {
		return RequestResult{}, fmt.Errorf("request to %s: %w", name, err)
	}
	defer resp.Body.Close()
	const max = 64 << 10
	b, _ := io.ReadAll(io.LimitReader(resp.Body, max+1))
	out := RequestResult{Status: resp.StatusCode, Headers: map[string]string{}, Body: string(b)}
	if len(b) > max {
		out.Body, out.Truncated = string(b[:max]), true
	}
	for k, v := range resp.Header {
		out.Headers[k] = strings.Join(v, ", ")
	}
	return out, nil
}

// FollowLogs writes a pod's or deployment's new output to w as it comes,
// one "pod | line" per line, until ctx ends; without follow it writes the
// last tail lines and returns.
func (m *Manager) FollowLogs(ctx context.Context, ws, kind, name, pod string, tail int, follow bool, w io.Writer, flush func()) error {
	if kind == "pod" {
		if o, err := (podKind{m}).get(ctx, ws, name); err == nil && o.Meta != nil && o.Meta.Owner != "" {
			_, dep, _ := strings.Cut(o.Meta.Owner, "/")
			kind, name, pod = "deployment", dep, o.Name
		}
	}
	s, err := m.workload(ctx, ws, kind, name)
	if err != nil {
		return err
	}
	lines, err := m.WorkloadLogs(ctx, s, pod, tail)
	if err != nil {
		return err
	}
	bw := bufio.NewWriter(w)
	last := time.Time{}
	seen := map[string]bool{}
	emit := func(l LogLine) {
		key := l.Pod + l.Time.String() + l.Text
		if seen[key] {
			return
		}
		seen[key] = true
		fmt.Fprintf(bw, "%s | %s\n", l.Pod, l.Text)
		if l.Time.After(last) {
			last = l.Time
		}
	}
	for _, l := range lines {
		emit(l)
	}
	_ = bw.Flush()
	flush()
	for follow {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Second):
		}
		lines, err := m.WorkloadLogs(ctx, s, pod, 500)
		if err != nil {
			return err
		}
		if len(seen) > 20000 {
			seen = map[string]bool{}
		}
		for _, l := range lines {
			if !l.Time.Before(last) {
				emit(l)
			}
		}
		_ = bw.Flush()
		flush()
	}
	return nil
}

func (m *Manager) serviceObject(ctx context.Context, s domain.Service) resource.Object {
	owner := workloadKind(s) + "/" + s.Name
	spec := resource.ServiceSpec{Selector: owner}
	ports := make([]string, 0, len(s.Ports))
	for _, p := range s.Ports {
		spec.Ports = append(spec.Ports, resource.Port{Port: p.Target, Name: p.Name})
		ports = append(ports, fmt.Sprintf("%s:%d", s.Name, p.Target))
	}
	st := m.Orch.Status(s)
	status := &resource.Status{State: resource.StateReady, Summary: fmt.Sprintf("%s (%d ready)", strings.Join(ports, ", "), st.Ready),
		Details: map[string]any{"address": ports, "ready": st.Ready}}
	if st.Ready == 0 {
		status.State, status.Reason = resource.StateProgressing, "NoReadyPods"
		status.Message = "no pod of " + owner + " is ready to answer"
		if s.Stopped {
			status.State = resource.StateStopped
		}
	}
	return resource.Object{Kind: "service", Name: s.Name, Project: m.ProjectName(ctx, s.WorkspaceID, s.ProjectID),
		Spec: resource.EncodeSpec(spec), Status: status, Meta: &resource.Meta{Owner: owner, CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt}}
}

// Version is one version of a deployment as people see it: when, by whom
// and from where, what changed, how its rollout went, and its fields as
// the file shows them.
type Version struct {
	Number       int            `json:"number"`
	Current      bool           `json:"current,omitempty"`
	CreatedAt    time.Time      `json:"createdAt"`
	Source       string         `json:"source"`
	By           string         `json:"by,omitempty"`
	Changes      []string       `json:"changes"`
	RestoredFrom int            `json:"restoredFrom,omitempty"`
	State        string         `json:"state"`
	Reason       string         `json:"reason,omitempty"`
	Spec         map[string]any `json:"spec"`
}

// revisionList lists a deployment's versions, newest first.
func (m *Manager) revisionList(ctx context.Context, ws string, s domain.Service) ([]Version, error) {
	revs, err := m.Revisions(ctx, ws, s.Name)
	if err != nil {
		return nil, err
	}
	vols := m.volumeNames(ctx, ws)
	names := map[string]string{}
	out := make([]Version, 0, len(revs))
	for _, r := range revs {
		v := Version{Number: r.Number, Current: r.Number == s.Revision, CreatedAt: r.CreatedAt, Source: r.Source,
			Changes: r.Changes, RestoredFrom: r.RestoredFrom, State: r.State, Reason: r.Reason,
			Spec: resource.EncodeSpec(workloadSpec(r.Spec, vols))}
		if v.Changes == nil {
			v.Changes = []string{}
		}
		if r.Actor != "" && r.Actor != "system" {
			if _, ok := names[r.Actor]; !ok {
				if u, err := m.Store.UserByID(ctx, r.Actor); err == nil {
					names[r.Actor] = u.Name
				}
			}
			v.By = names[r.Actor]
		} else {
			v.By = r.Actor
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Number > out[j].Number })
	return out, nil
}
