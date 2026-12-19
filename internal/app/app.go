// Package app is the composition root: it wires configuration, storage,
// engine, agent, scheduler and HTTP server together and runs them.
package app

import (
	"capivaraflow/internal/autodeploy"
	"capivaraflow/internal/backup"
	"capivaraflow/internal/dnscert"
	"capivaraflow/internal/domain"
	"capivaraflow/internal/netguard"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"capivaraflow/internal/agent"
	"capivaraflow/internal/api"
	"capivaraflow/internal/config"
	"capivaraflow/internal/container"
	"capivaraflow/internal/crypto"
	"capivaraflow/internal/docker"
	"capivaraflow/internal/engine"
	"capivaraflow/internal/eventbus"
	"capivaraflow/internal/events"
	"capivaraflow/internal/infra"
	"capivaraflow/internal/jobs"
	"capivaraflow/internal/llm"
	"capivaraflow/internal/media"
	"capivaraflow/internal/modules"
	"capivaraflow/internal/nodes"
	"capivaraflow/internal/nodes/core"
	"capivaraflow/internal/nodes/native"
	"capivaraflow/internal/oauthconn"
	"capivaraflow/internal/orchestrator"
	"capivaraflow/internal/room"
	"capivaraflow/internal/routing"
	"capivaraflow/internal/runconfig"
	"capivaraflow/internal/scheduler"
	"capivaraflow/internal/script"
	"capivaraflow/internal/store"
	"capivaraflow/internal/ui"
	"capivaraflow/internal/update"
	"capivaraflow/internal/userdata"
	official "capivaraflow/modules"
)

// Version is set at build time with -ldflags "-X capivaraflow/internal/app.Version=...".
var Version = "dev"

// App holds every long-lived component.
type App struct {
	Cfg       *config.Config
	Log       *slog.Logger
	Store     *store.Store
	Vault     *crypto.Vault
	Bus       *eventbus.Bus
	Registry  *nodes.Registry
	Engine    *engine.Engine
	LLM       *llm.Manager
	Agent     *agent.Agent
	Rooms     *room.Service
	Scheduler *scheduler.Scheduler
	OAuth     *oauthconn.Service
	// Containers and Orchestrator are nil when containers are unavailable.
	Containers   container.Engine
	Orchestrator *orchestrator.Orchestrator
	Jobs         *jobs.Runner
	Routes       *routing.Router
	// Access writes the access log of routes.
	Access  *routing.AccessLog
	Infra   *infra.Manager
	Modules *modules.Manager
	// UserData keeps the workspaces' tables, apart from capivaraflow's database.
	UserData *userdata.Store
	// Events records what the infrastructure layer does, per object.
	Events *events.Recorder
	// Backups makes copies of the whole server, on a schedule or on request.
	Backups *backup.Manager
	// DNSCert keeps the certificate proved through DNS (HTTPS on a private
	// network); set when the server starts.
	DNSCert *dnscert.Manager

	// Ports 443 and 80 opened for the DNS name (see privateListeners).
	privMu        sync.Mutex
	privTried     bool
	privPort      string
	privServers   []*http.Server
	publicHandler http.Handler
}

// NewLogger builds the process logger.
func NewLogger(cfg *config.Config) *slog.Logger {
	level := slog.LevelInfo
	switch strings.ToLower(cfg.LogLevel) {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	opts := &slog.HandlerOptions{Level: level}
	if cfg.LogFormat == "json" {
		return slog.New(slog.NewJSONHandler(os.Stdout, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stdout, opts))
}

// OpenStore connects to the database and applies migrations when enabled.
func OpenStore(ctx context.Context, cfg *config.Config, log *slog.Logger, migrate bool) (*store.Store, error) {
	st, err := store.Open(cfg.DBDriver, cfg.DBDSN)
	if err != nil {
		return nil, err
	}
	if migrate {
		applied, err := st.Migrate(ctx)
		if err != nil {
			st.Close()
			return nil, fmt.Errorf("migrate: %w", err)
		}
		if len(applied) > 0 {
			log.Info("migrations applied", "names", applied)
		}
	}
	return st, nil
}

// New wires the application.
func New(ctx context.Context, cfg *config.Config) (*App, error) {
	log := NewLogger(cfg)
	if cfg.DataDirLegacy {
		abs, _ := filepath.Abs(cfg.DataDir)
		log.Warn("using the data folder of an older release, because its database is here; set data_dir (or --data-dir) to keep it, or move it to the new default",
			"data_dir", abs)
	}
	// Every outbound connection a workflow, the assistant or a connection
	// makes passes this policy (loopback, metadata and private ranges are
	// refused unless the configuration opens them).
	if err := netguard.Configure(netguard.Config{AllowPrivate: cfg.OutboundAllowPrivate, Allow: cfg.OutboundAllow}); err != nil {
		return nil, err
	}
	st, err := OpenStore(ctx, cfg, log, cfg.AutoMigrate)
	if err != nil {
		return nil, err
	}
	vault, err := OpenVault(ctx, cfg, st, log)
	if err != nil {
		st.Close()
		return nil, err
	}
	if err := systemWorkspace(ctx, cfg, st, log); err != nil {
		st.Close()
		return nil, err
	}
	if cfg.CodeRuntimesErr != nil {
		st.Close()
		return nil, fmt.Errorf("code_runtimes in the configuration: %w", cfg.CodeRuntimesErr)
	}
	runtimes, err := script.MergeRuntimes(cfg.CodeRuntimes)
	if err != nil {
		st.Close()
		return nil, err
	}
	core.SetCodeRuntimes(runtimes)
	reg := nodes.NewRegistry()
	reg.Register(core.All()...)
	reg.Register(native.All()...)
	reg.RegisterCredential(native.Credentials()...)
	reg.RegisterCredential(core.Credentials()...)
	builtin := ownNames(reg)
	mods := &modules.Manager{Dir: filepath.Join(cfg.DataDir, "modules"), Registry: reg, JS: script.New(2 * time.Second), Log: log,
		Reserved: func(id string) bool { return builtin[id] }, Included: official.FS}
	if err := mods.LoadAll(); err != nil {
		log.Warn("modules not loaded", "err", err)
	}

	bus := eventbus.New()
	mgr := llm.NewManager(st, vault, llm.EnvConfig{AnthropicKey: cfg.AnthropicAPIKey, OpenAIKey: cfg.OpenAIAPIKey,
		OpenAIBaseURL: cfg.OpenAIBaseURL, OllamaBaseURL: cfg.OllamaBaseURL, NvidiaKey: cfg.NvidiaAPIKey, DefaultModel: cfg.DefaultLLMModel})
	envVars := map[string]any{}
	for _, k := range cfg.AllowedEnvVars {
		envVars[k] = os.Getenv(k)
	}
	udata := userdata.New(filepath.Join(cfg.DataDir, "userdata"))
	ctrs, err := containerEngine(cfg, log)
	if err != nil {
		return nil, err
	}
	opts := engine.Options{
		Workers: cfg.Workers, Timeout: cfg.ExecTimeout, EnvVars: envVars,
		Containers: ctrs, Runtimes: script.RuntimeMap(runtimes), UserData: udata}
	if cfg.PublicHost != "" {
		opts.PublicURL = "https://" + cfg.PublicHost
	} else {
		host := cfg.Address
		if host == "" || host == "0.0.0.0" || host == "::" {
			host = "localhost"
		}
		opts.PublicURL = "http://" + net.JoinHostPort(host, cfg.Port)
	}
	var orch *orchestrator.Orchestrator
	var runner *jobs.Runner
	var dialer routing.Dialer = routing.NoServices{}
	runCfg := runconfig.New(st, vault)
	rec := events.New(st, log)
	if ctrs != nil {
		orch = orchestrator.New(st, ctrs, log)
		runner = jobs.New(st, ctrs, log)
		orch.UseConfig(runCfg)
		runner.UseConfig(runCfg)
		orch.UseEvents(rec)
		runner.UseEvents(rec)
		opts.Services, opts.Jobs, dialer = orch, runner, orch
	}
	eng := engine.New(reg, script.New(2*time.Second), st, bus, vault, mgr, opts, log)
	oauth := &oauthconn.Service{Store: st, Vault: vault, Type: reg.Credential}
	eng.SetCredentialResolver(oauth.Resolve)
	ag := agent.New(st, eng, mgr, bus, log)
	ag.SetUserData(udata)
	ag.SetPublicURL(opts.PublicURL)
	ag.SetMedia(&media.Library{Dir: filepath.Join(cfg.DataDir, "media"), Records: st})
	mcpHost := cfg.Address
	if mcpHost == "" || mcpHost == "0.0.0.0" || mcpHost == "::" {
		mcpHost = "127.0.0.1"
	}
	ag.SetMCPURL("http://" + net.JoinHostPort(mcpHost, cfg.Port) + "/api/mcp/agent")
	sch := scheduler.New(st, eng, log)
	sch.Secrets = eng.CredentialData
	sch.IsHook = func(typ string) bool {
		n, ok := reg.Get(typ)
		_, hook := n.(nodes.HookTrigger)
		return ok && hook
	}
	mods.InUse = sch.HooksInUse
	routes := routing.New(st, dialer, log)
	routes.UseEvents(rec)
	access := routing.NewAccessLog(st, time.Duration(cfg.AccessLogDays)*24*time.Hour)
	routes.UseAccessLog(access)
	im := &infra.Manager{Store: st, Orch: orch, Jobs: runner, Routes: routes, Builder: builderFor(ctrs, st, runCfg), Config: runCfg, Recorder: rec,
		Engine: ctrs, ImageGC: infra.ImageGC{HighPercent: cfg.ImageGCHigh, LowPercent: cfg.ImageGCLow, Every: cfg.ImageGCInterval},
		VolumeUploadMax: int64(max(cfg.VolumeUploadMaxMB, 0)) << 20, BuildContextMax: int64(max(cfg.BuildContextMaxMB, 0)) << 20}
	if vault != nil {
		im.Vault = vault
	}
	if ports, err := routing.ParseTCPPorts(cfg.TCPPorts); err == nil {
		im.TCPPorts = ports
	}
	// Pods and jobs read secrets and configs through the manager.
	runCfg.UseSources(im)
	if orch != nil {
		// Routes reach services of one's own (chosen by label) through the
		// manager, and new pods are found by those services' names.
		routes.SetDialer(im)
		orch.UseAliases(func(s domain.Service) []string { return im.ServiceAliases(context.Background(), s) })
	}
	if im.Builder != nil {
		eng.SetImages(im)
	}
	eng.SetInfra(stepInfra{im})
	if n, ok := ctrs.(*container.Native); ok && n != nil {
		n.BeforePull = im.BeforePull(log)
	}
	if err := st.FailBuildingImages(context.Background()); err != nil {
		log.Warn("image builds", "err", err)
	}
	ag.SetInfra(im)
	backups := &backup.Manager{DataDir: cfg.DataDir, Dir: cfg.BackupDir, Keep: cfg.BackupKeep, Volumes: cfg.BackupVolumes,
		Driver: st.Driver(), Version: Version, Snap: snapshots{st: st, ud: udata}, Log: log}
	if nat, ok := ctrs.(*container.Native); ok {
		backups.VolumesDir = filepath.Join(cfg.DataDir, "containers", "volumes")
		backups.PackVolume = nat.PackVolume
	}
	rooms := &room.Service{Store: st, Providers: mgr, Bus: bus, Log: log, Parallel: cfg.RoomParallel,
		Tasks: room.AgentTasks{Agent: ag, Store: st}, Workflows: room.GraphSummary{Store: st, Registry: reg}}
	return &App{Cfg: cfg, Log: log, Store: st, Vault: vault, Bus: bus, Registry: reg, Engine: eng, LLM: mgr, Agent: ag, Rooms: rooms, Scheduler: sch,
		Containers: ctrs, Orchestrator: orch, Jobs: runner, Routes: routes, Access: access, UserData: udata, Infra: im, Modules: mods, OAuth: oauth, Events: rec, Backups: backups}, nil
}

// Run starts workers, triggers and the HTTP server until ctx is canceled.
func (a *App) Run(sig context.Context) error {
	// sig ends when the server is asked to stop. Its parts run on a context
	// of their own, so they keep working while it drains (see drain): the
	// schedules still queue their runs, requests are still answered.
	ctx, stopAll := context.WithCancel(context.WithoutCancel(sig))
	defer stopAll()
	defer a.Store.Close()
	defer a.UserData.Close()
	spa, err := ui.NewSPA()
	if err != nil {
		return err
	}
	a.Routes.AppPage = spa.ServeApp
	engCtx, stopEngine := context.WithCancel(context.Background())
	a.Engine.Start(engCtx)
	a.Events.Start(ctx)
	if a.Access != nil {
		go a.Access.Run(ctx)
	}
	if a.Orchestrator != nil {
		a.Orchestrator.Start(ctx)
	}
	if a.Jobs != nil {
		a.Jobs.Start(ctx)
	}
	var certs *certReloader
	if a.Cfg.TLSCertFile != "" || a.Cfg.TLSKeyFile != "" {
		var err error
		if certs, err = newCertReloader(a.Cfg.TLSCertFile, a.Cfg.TLSKeyFile); err != nil {
			stopEngine()
			return err
		}
	}
	acmeCerts := a.setupRouteTLS(ctx, certs)
	if err := a.Routes.Reload(ctx); err != nil {
		a.Log.Warn("routes: load", "error", err)
	}
	if ports, err := routing.ParseTCPPorts(a.Cfg.TCPPorts); err != nil {
		a.Log.Warn("tcp routes are off", "error", err)
	} else if ports.Min > 0 {
		a.Routes.ServeTCP(ctx, a.Cfg.TCPHost, ports)
	}
	if err := a.Scheduler.Start(ctx); err != nil {
		stopEngine()
		return fmt.Errorf("start scheduler: %w", err)
	}
	go a.maintenance(ctx)
	// What an administrator chose in the panel wins over the configuration
	// file, which only gives the values a new server starts with.
	schedule := a.Cfg.BackupSchedule
	if raw, err := a.Store.Setting(ctx, backupSetting); err == nil {
		var set backup.Settings
		if json.Unmarshal([]byte(raw), &set) == nil && set.Validate() == nil {
			schedule, a.Backups.Keep, a.Backups.KeepDays = set.Schedule, set.Keep, set.KeepDays
		}
	}
	a.Backups.Persist = func(ctx context.Context, set backup.Settings) error {
		raw, err := json.Marshal(set)
		if err != nil {
			return err
		}
		return a.Store.SetSetting(ctx, backupSetting, string(raw))
	}
	if err := a.Backups.Start(schedule); err != nil {
		a.Log.Warn("backups are not scheduled", "error", err)
	}
	defer a.Backups.Stop()
	a.Infra.StartImageGC(ctx, a.Log)

	closing := make(chan struct{})
	var manifests *autodeploy.Watcher
	var apiSrv *api.Server
	if a.Cfg.ManifestsDir != "" {
		manifests = &autodeploy.Watcher{Dir: a.Cfg.ManifestsDir, Log: a.Log, Workspaces: a.Store.AllWorkspaces,
			Apply: func(ctx context.Context, ws domain.Workspace, data []byte) (string, error) {
				return applyManifest(ctx, a.Store, apiSrv, ws, data)
			}}
	}
	updates := a.updates(ctx)
	autoUpdate := a.autoUpdates(ctx, updates)
	apiSrv = api.New(api.Deps{Store: a.Store, Engine: a.Engine, Agent: a.Agent, Rooms: a.Rooms, LLM: a.LLM, Scheduler: a.Scheduler,
		Bus: a.Bus, Vault: a.Vault, Log: a.Log, SecureCookies: a.Cfg.SecureCookies, SecureHost: secureHost(a.Cfg), TrustedProxies: a.Cfg.TrustedProxies, Version: Version, SPA: spa,
		Containers: a.Containers, Orchestrator: a.Orchestrator, Infra: a.Infra, Modules: a.Modules, OAuth: a.OAuth, ContainerNote: containerNote(a.Containers), UserData: a.UserData,
		Media:   &media.Library{Dir: filepath.Join(a.Cfg.DataDir, "media"), Records: a.Store},
		Closing: closing, Updates: updates, AutoUpdate: autoUpdate, Backups: a.Backups, HTTPS: a.DNSCert, Manifests: manifests, MCP: a.Cfg.MCPEnabled, MCPOrigins: a.Cfg.MCPAllowedOrigins, PublicHost: a.Cfg.PublicHost,
		LegalOperator: a.Cfg.LegalOperator, LegalContact: a.Cfg.LegalContact})
	// The visitor's address (from a trusted proxy's X-Forwarded-For) is
	// known before routes: their access log and applications see it.
	handler := apiSrv.RealIP(a.Routes.Wrap(apiSrv.Handler()))
	if manifests != nil {
		go manifests.Run(ctx) // after Handler: it applies files through the API
	}
	go a.keepCtlFile(ctx, certs != nil)
	srv := &http.Server{
		Addr:              net.JoinHostPort(a.Cfg.Address, a.Cfg.Port),
		Handler:           a.httpsRedirect(handler),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	public, err := a.publicServers(handler)
	if err != nil {
		stopEngine()
		return err
	}
	if acmeCerts != nil {
		go acmeCerts.Run(ctx)
	}
	a.privMu.Lock()
	a.publicHandler = handler
	a.privMu.Unlock()
	a.privateListeners()
	go a.DNSCert.Run(ctx)
	// Without a certificate of its own, capivaraflow's port answers HTTP and
	// HTTPS: the DNS certificate, when there is one, serves the second.
	mainLn, err := listen(srv.Addr)
	if err != nil {
		stopEngine()
		return fmt.Errorf("listen on %s: %w", srv.Addr, err)
	}
	if certs == nil {
		ln := mainLn
		srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: a.DNSCert.GetCertificate, NextProtos: []string{"h2", "http/1.1"}}
		mainLn = newDualListener(ln, srv.TLSConfig)
	}
	scheme := "http://"
	if certs != nil {
		srv.TLSConfig, scheme = certs.config(), "https://"
	}
	errCh := make(chan error, 1)
	go func() {
		a.Log.Info("capivaraflow is running", "url", scheme+srv.Addr, "database", a.Store.Driver(), "config", a.Cfg.File, "version", Version)
		var err error
		if certs != nil {
			err = srv.ServeTLS(mainLn, "", "")
		} else {
			err = srv.Serve(mainLn)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()
	select {
	case <-sig.Done():
	case err := <-errCh:
		stopEngine()
		return err
	}
	a.drain()
	stopAll()
	a.Log.Info("shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	close(closing)
	a.privMu.Lock()
	public = append(public, a.privServers...)
	a.privMu.Unlock()
	for _, p := range public {
		_ = p.Shutdown(shutCtx)
	}
	_ = srv.Shutdown(shutCtx)
	stopEngine()
	a.Engine.Stop()
	return nil
}

// updates returns the release checker, or nil when update checks are off. It
// looks for a new release shortly after start and then twice a day.
func (a *App) updates(ctx context.Context) *update.Checker {
	if !a.Cfg.UpdateCheck {
		return nil
	}
	k := &update.Checker{Client: &update.Client{Repository: a.Cfg.UpdateRepository,
		API: a.Cfg.UpdateAPIURL, Download: a.Cfg.UpdateDownloadURL}, Current: Version,
		RequestFile: a.Cfg.UpdateRequestFile, Every: 12 * time.Hour}
	go func() {
		t := time.NewTimer(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				k.Refresh(ctx)
				if st := k.Status(ctx, false); st.Available {
					a.Log.Info("a new capivaraflow release is available", "current", Version, "latest", st.Latest.Version)
				}
				t.Reset(12 * time.Hour)
			}
		}
	}()
	return k
}

// autoUpdates installs new releases on its own when an administrator chose
// so (Settings > Updates, or update.auto in the configuration). It takes the
// panel's path: a backup, then the request the root updater acts on. Nil
// when update checks are off.
func (a *App) autoUpdates(ctx context.Context, k *update.Checker) *update.Auto {
	if k == nil {
		return nil
	}
	au := &update.Auto{Source: k, Defaults: update.AutoSettings{Mode: a.Cfg.UpdateAuto, At: a.Cfg.UpdateAutoAt, Schedule: a.Cfg.UpdateAutoSchedule},
		Get: a.Store.Setting, Set: a.Store.SetSetting,
		Apply: func(ctx context.Context, version string) (string, error) {
			var backupFirst func(context.Context) (string, error)
			if a.Backups != nil {
				backupFirst = func(ctx context.Context) (string, error) {
					info, err := a.Backups.Create(ctx, "update")
					if errors.Is(err, backup.ErrBusy) {
						// someone else is backing up (a manual update, say): try again later
						err = fmt.Errorf("%w: %w", update.ErrBusy, err)
					}
					return info.Name, err
				}
			}
			return k.RequestWithBackup(ctx, version, backupFirst)
		},
		Audit: func(ctx context.Context, action, version string, details map[string]any) {
			a.Log.Info("automatic update", "action", action, "version", version)
			if err := a.Store.Audit(ctx, domain.AuditEvent{Actor: domain.ActorSystem, Action: action,
				Target: version, TargetName: version, Details: details}); err != nil {
				a.Log.Warn("audit failed", "error", err)
			}
		}}
	if d := au.Defaults.Normalize(); d.Validate() != nil {
		a.Log.Warn("update.auto / update.auto_schedule / update.auto_at are not valid; only notifying", "error", d.Validate())
	}
	go au.Run(ctx)
	return au
}

func (a *App) maintenance(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	retention := time.Duration(a.Cfg.ExecRetentionDays) * 24 * time.Hour
	for {
		_ = a.Store.PurgeExpiredSessions(ctx)
		if err := a.Store.PurgeExecutions(ctx, time.Now().Add(-retention)); err != nil {
			a.Log.Warn("purge executions", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// containerEngine picks what runs capivaraflow's own containers. "auto" prefers
// the built-in engine (no extra software); "docker" uses the daemon at
// docker_host.
func containerEngine(cfg *config.Config, log *slog.Logger) (container.Engine, error) {
	mode := strings.ToLower(strings.TrimSpace(cfg.ContainerEngine))
	switch mode {
	case "off", "none", "disabled":
		log.Info("containers are disabled")
		return nil, nil
	case "docker":
		dock, err := docker.New(cfg.DockerHost)
		if err != nil {
			return nil, err
		}
		log.Info("containers run on Docker", "host", cfg.DockerHost)
		return container.Docker{C: dock}, nil
	case "", "auto", "builtin", "built-in":
	default:
		return nil, fmt.Errorf("container_engine must be auto, builtin, docker or off (got %q)", cfg.ContainerEngine)
	}
	n, err := container.NewNative(filepath.Join(cfg.DataDir, "containers"), log)
	if err == nil {
		if note := n.LimitsNote(); note != "" {
			log.Info("built-in container engine ready", "limits", note)
		} else {
			log.Info("built-in container engine ready", "limits", "enforced")
		}
		return n, nil
	}
	if mode == "builtin" || mode == "built-in" {
		return nil, err
	}
	// Fall back to a Docker daemon the capi local user can already reach.
	if dock, derr := docker.New(cfg.DockerHost); derr == nil {
		vctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, verr := dock.Version(vctx)
		cancel()
		if verr == nil {
			log.Info("built-in container engine unavailable; using Docker", "reason", err, "host", cfg.DockerHost)
			return container.Docker{C: dock}, nil
		}
	}
	log.Warn("containers are unavailable", "reason", err)
	return nil, nil
}

func containerNote(e container.Engine) string {
	if n, ok := e.(*container.Native); ok && n != nil {
		return n.LimitsNote()
	}
	return ""
}

// backupSetting is the instance setting holding the backup schedule and
// retention chosen in the panel.
const backupSetting = "backup"

// drain is the first part of stopping: the engine starts no more
// executions (what arrives stays queued for the next start) and the server
// waits for the executions and assistant answers under way, up to
// exec.drain_timeout, while it goes on answering requests. A restart or an
// update then cuts nothing short that could finish in that time. A second
// signal, or an administrator's "restart now" (POST /restart/now), ends
// the wait at once.
func (a *App) drain() {
	a.Engine.Drain()
	again := make(chan os.Signal, 1)
	signal.Notify(again, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(again)
	waitForWork(a.Log, a.Cfg.DrainTimeout, func() (int, int) { return a.Engine.Busy(), a.Agent.Answering() }, a.Engine, again)
}

// waitForWork waits until busy counts no executions and assistant answers,
// up to limit, or until a second signal (again) or an administrator
// (eng.WaitStopped) says not to wait.
func waitForWork(log *slog.Logger, limit time.Duration, busy func() (int, int), eng *engine.Engine, again <-chan os.Signal) {
	ex, conv := busy()
	if ex+conv == 0 || limit <= 0 {
		return
	}
	log.Info("stopping: waiting for running work to finish", "executions", ex, "conversations", conv, "limit", limit.String())
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	eng.WaitUntil(time.Now().Add(limit))
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-again:
			ex, conv = busy()
			log.Warn("stopping now: asked again", "executions cut", ex, "conversations cut", conv)
			return
		case <-eng.WaitStopped():
			ex, conv = busy()
			log.Warn("stopping now: an administrator asked not to wait", "executions cut", ex, "conversations cut", conv)
			return
		case <-ctx.Done():
			ex, conv = busy()
			log.Warn("stopping: the wait reached its limit", "executions cut", ex, "conversations cut", conv)
			return
		case <-t.C:
			if ex, conv = busy(); ex+conv == 0 {
				log.Info("stopping: nothing is running any more")
				return
			}
		}
	}
}

// ownNames lists the first word of capivaraflow's own step and connection
// types (http, table, slack...): a module cannot be called one of them.
func ownNames(reg *nodes.Registry) map[string]bool {
	own := map[string]bool{}
	for _, d := range reg.List() {
		own[strings.SplitN(d.Type, ".", 2)[0]] = true
	}
	for _, c := range reg.Credentials() {
		own[strings.SplitN(c.Name, ".", 2)[0]] = true
	}
	return own
}

// stepInfra is the infrastructure manager as workflow steps see it.
type stepInfra struct{ *infra.Manager }

// Act does an action for a running workflow (an action never changes a
// resource's fields, so the workflow need not manage it).
func (s stepInfra) Act(ctx context.Context, ws, workflowID, kind, name, action string, args map[string]any) (any, error) {
	return s.Manager.Act(ctx, ws, kind, name, action, args, infra.Opts{Workflow: workflowID})
}
