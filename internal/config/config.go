// Package config loads runtime configuration with viper. Values come from,
// in order of precedence: command-line flags, CAPIVARAFLOW_* environment
// variables, a YAML config file (capivaraflow.yaml) and the defaults below.
package config

import (
	"capivaraflow/internal/script"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

// Config holds every runtime setting of the application.
type Config struct {
	Address string
	Port    string
	DataDir string
	// DataDirLegacy: data_dir was not set and the server kept using ./data,
	// the default of older releases, because its database is there.
	DataDirLegacy bool

	DBDriver string // sqlite | postgres | mysql
	DBDSN    string
	// MasterKeyFile names a file with the master key; the key itself is never
	// part of the configuration.
	MasterKeyFile string

	Workers       int
	SecureCookies bool
	// SecureCookiesSet: secure_cookies was set in the file or the
	// environment. When it was not, requests for public_host (served over
	// HTTPS) get Secure cookies anyway.
	SecureCookiesSet bool
	LogFormat        string // text | json
	LogLevel         string

	ExecTimeout       time.Duration
	ExecRetentionDays int
	// AccessLogDays is how long the access log of routes is kept.
	AccessLogDays int
	// TCPPorts is the range of server ports tcp routes may take
	// ("30000-30999"; empty: none) and TCPHost the address they listen on.
	TCPPorts string
	TCPHost  string
	// DrainTimeout is how long a stop waits for running work to finish.
	DrainTimeout time.Duration
	DockerHost   string // unix:///var/run/docker.sock or tcp://host:2375
	// ContainerEngine runs capivaraflow's own containers (Code languages,
	// container nodes, services): auto | builtin | docker | off.
	ContainerEngine string
	// ImageGCHigh and ImageGCLow are the disk use (percent) at which the
	// built-in engine starts and stops removing unused images (0: off);
	// ImageGCInterval is how often it checks.
	ImageGCHigh     int
	ImageGCLow      int
	ImageGCInterval time.Duration
	// VolumeUploadMaxMB is the largest file one upload writes into a volume.
	VolumeUploadMaxMB int
	// BuildContextMaxMB caps an uploaded build context, sent and unpacked.
	BuildContextMaxMB int
	// CodeRuntimes adds or overrides languages of the Code block (run in containers).
	CodeRuntimes    []script.Runtime
	CodeRuntimesErr error // set when code_runtimes could not be read
	AllowedEnvVars  []string
	AutoMigrate     bool
	DefaultLLMModel string
	AnthropicAPIKey string
	OpenAIAPIKey    string
	OpenAIBaseURL   string
	OllamaBaseURL   string
	NvidiaAPIKey    string
	// RoomParallel is how many agents on hosted APIs answer at once in a room.
	RoomParallel int

	// UpdateCheck looks up new releases on GitHub (twice a day).
	UpdateCheck bool
	// UpdateRepository is the GitHub repository releases come from.
	UpdateRepository string
	// UpdateRequestFile, set by the systemd installer, is where the app asks the
	// root updater for a version; without it the app only reports updates.
	UpdateRequestFile string
	// UpdateAPIURL and UpdateDownloadURL point at GitHub by default; a mirror or
	// GitHub Enterprise serving the same paths can stand in.
	UpdateAPIURL      string
	UpdateDownloadURL string
	// UpdateAuto (notify | auto), UpdateAutoSchedule (a cron line) and
	// UpdateAutoAt (HH:MM, used while the schedule is empty) are the automatic
	// update setting a server starts with; the panel's choice wins.
	UpdateAuto         string
	UpdateAutoSchedule string
	UpdateAutoAt       string

	// TLSCertFile and TLSKeyFile make capi local run HTTPS itself.
	TLSCertFile string
	TLSKeyFile  string

	// HTTPAddr and HTTPSAddr are the public listeners for routes (:80, :443).
	HTTPAddr  string
	HTTPSAddr string
	// PublicHost is capivaraflow's own domain on the public listeners.
	PublicHost string
	// ACMEEnabled requests certificates for routes with tls auto.
	ACMEEnabled   bool
	ACMEEmail     string
	ACMEDirectory string

	// MCPEnabled serves the control MCP endpoint (/mcp) for external agents.
	MCPEnabled bool
	// TrustedProxies are the reverse proxies whose X-Forwarded-For counts.
	TrustedProxies []string
	// OutboundAllowPrivate and OutboundAllow open private ranges and chosen
	// addresses to outbound connections (internal/netguard).
	OutboundAllowPrivate bool
	OutboundAllow        []string
	// MCPAllowedOrigins lists browser origins allowed to call /mcp.
	MCPAllowedOrigins []string

	// Backups (internal/backup): cron schedule (empty: off), how many to keep,
	// where they go, and whether named volumes are included.
	BackupSchedule string
	// LegalOperator and LegalContact name who runs the server, in its terms
	// of use and privacy notice.
	LegalOperator, LegalContact string
	// CtlFile writes data_dir/ctl.yaml for capi on the server.
	CtlFile bool
	// ManifestsDir is the folder applied automatically ("" when turned off).
	ManifestsDir  string
	BackupKeep    int
	BackupDir     string
	BackupVolumes bool

	// File is the config file that was read, if any.
	File string
}

// New creates a viper instance with defaults and environment binding.
// Flags are bound to it by the commands; ReadFile adds the config file.
func New() *viper.Viper {
	v := viper.New()
	for _, k := range Keys {
		v.SetDefault(k.Name, k.Default)
	}
	v.SetEnvPrefix("CAPIVARAFLOW")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()
	// Conventional provider variables work too.
	_ = v.BindEnv("llm.anthropic_api_key", "CAPIVARAFLOW_LLM_ANTHROPIC_API_KEY", "ANTHROPIC_API_KEY")
	_ = v.BindEnv("llm.openai_api_key", "CAPIVARAFLOW_LLM_OPENAI_API_KEY", "OPENAI_API_KEY")
	_ = v.BindEnv("llm.openai_base_url", "CAPIVARAFLOW_LLM_OPENAI_BASE_URL", "OPENAI_BASE_URL")
	_ = v.BindEnv("llm.ollama_base_url", "CAPIVARAFLOW_LLM_OLLAMA_BASE_URL", "OLLAMA_BASE_URL")
	_ = v.BindEnv("llm.nvidia_api_key", "CAPIVARAFLOW_LLM_NVIDIA_API_KEY", "NVIDIA_API_KEY")
	_ = v.BindEnv("llm.default_model", "CAPIVARAFLOW_LLM_DEFAULT_MODEL", "CAPIVARAFLOW_DEFAULT_MODEL")
	return v
}

// ReadFile loads configFile, or searches for capivaraflow.yaml in the current
// directory, the user config directory and /etc/capivaraflow, then config.yaml in
// the install prefix of the binary (/opt/capivaraflow/config.yaml). A missing file is
// only an error when it was named explicitly.
func ReadFile(v *viper.Viper, configFile string) error {
	if configFile == "" {
		// Look for the file by its full name: viper's own search also accepts a
		// file called just "capivaraflow", which is the binary itself when it is run
		// from its own folder (./capivaraflow server start).
		dirs := []string{"."}
		if dir, err := os.UserConfigDir(); err == nil {
			dirs = append(dirs, filepath.Join(dir, "capivaraflow"))
		}
		dirs = append(dirs, "/etc/capivaraflow")
		// An installed binary (<prefix>/bin/capi) finds <prefix>/config.yaml,
		// so admin commands on the server need no --config.
		if exe, err := os.Executable(); err == nil {
			if exe, err = filepath.EvalSymlinks(exe); err == nil && filepath.Base(filepath.Dir(exe)) == "bin" {
				dirs = append(dirs, filepath.Dir(filepath.Dir(exe)))
			}
		}
	search:
		for _, d := range dirs {
			for _, name := range []string{"capivaraflow.yaml", "capivaraflow.yml", "config.yaml"} {
				if name == "config.yaml" && d != dirs[len(dirs)-1] {
					continue
				}
				if st, err := os.Stat(filepath.Join(d, name)); err == nil && st.Mode().IsRegular() {
					configFile = filepath.Join(d, name)
					break search
				}
			}
		}
		if configFile == "" {
			return nil
		}
	}
	v.SetConfigFile(configFile)
	return v.ReadInConfig()
}

// BindServeFlags registers the flags of the serve command and binds them.
func BindServeFlags(v *viper.Viper, fs *pflag.FlagSet) {
	fs.String("address", "127.0.0.1", "address to listen on")
	fs.String("port", "7731", "port to listen on")
	fs.String("data-dir", "", "directory for the SQLite database and files (default: /opt/capivaraflow/data for root, ~/.capivaraflow/data for anyone else)")
	fs.Int("workers", 8, "number of workflow worker goroutines")
	fs.String("container-engine", "auto", "engine for capivaraflow's containers: auto (built-in when the kernel allows it), builtin, docker or off")
	fs.String("http-addr", "", "public HTTP listener for routes, e.g. :80")
	fs.String("https-addr", "", "public HTTPS listener for routes, e.g. :443")
	fs.String("master-key-file", "", "file holding the master key (default: $CAPIVARAFLOW_MASTER_KEY or $CAPIVARAFLOW_MASTER_KEY_FILE)")
	_ = v.BindPFlag("address", fs.Lookup("address"))
	_ = v.BindPFlag("port", fs.Lookup("port"))
	_ = v.BindPFlag("data_dir", fs.Lookup("data-dir"))
	_ = v.BindPFlag("workers", fs.Lookup("workers"))
	_ = v.BindPFlag("master_key_file", fs.Lookup("master-key-file"))
	_ = v.BindPFlag("container_engine", fs.Lookup("container-engine"))
	_ = v.BindPFlag("http_addr", fs.Lookup("http-addr"))
	_ = v.BindPFlag("https_addr", fs.Lookup("https-addr"))
}

// BindDBFlags registers database flags shared by every command.
func BindDBFlags(v *viper.Viper, fs *pflag.FlagSet) {
	fs.String("db-driver", "sqlite", "database driver: sqlite, postgres or mysql")
	fs.String("db-dsn", "", "database connection string (default: SQLite file in the data dir)")
	_ = v.BindPFlag("db.driver", fs.Lookup("db-driver"))
	_ = v.BindPFlag("db.dsn", fs.Lookup("db-dsn"))
}

// Load builds the Config from a viper instance.
func Load(v *viper.Viper) *Config {
	cfg := &Config{
		Address:              v.GetString("address"),
		UpdateCheck:          v.GetBool("update.check"),
		UpdateRepository:     v.GetString("update.repository"),
		UpdateRequestFile:    v.GetString("update.request_file"),
		UpdateAPIURL:         strings.TrimRight(v.GetString("update.api_url"), "/"),
		UpdateDownloadURL:    strings.TrimRight(v.GetString("update.download_url"), "/"),
		UpdateAuto:           v.GetString("update.auto"),
		UpdateAutoAt:         v.GetString("update.auto_at"),
		UpdateAutoSchedule:   v.GetString("update.auto_schedule"),
		Port:                 v.GetString("port"),
		DataDir:              strings.TrimSpace(v.GetString("data_dir")),
		MasterKeyFile:        v.GetString("master_key_file"),
		DBDriver:             strings.ToLower(v.GetString("db.driver")),
		DBDSN:                v.GetString("db.dsn"),
		Workers:              v.GetInt("workers"),
		SecureCookies:        v.GetBool("secure_cookies"),
		LogFormat:            v.GetString("log.format"),
		LogLevel:             v.GetString("log.level"),
		ExecTimeout:          v.GetDuration("exec.timeout"),
		ExecRetentionDays:    v.GetInt("exec.retention_days"),
		AccessLogDays:        v.GetInt("routes.access_log_days"),
		TCPPorts:             v.GetString("routes.tcp_ports"),
		TCPHost:              v.GetString("routes.tcp_host"),
		DrainTimeout:         v.GetDuration("exec.drain_timeout"),
		DockerHost:           v.GetString("docker_host"),
		ContainerEngine:      v.GetString("container_engine"),
		ImageGCHigh:          v.GetInt("containers.image_gc_high"),
		ImageGCLow:           v.GetInt("containers.image_gc_low"),
		ImageGCInterval:      v.GetDuration("containers.image_gc_interval"),
		VolumeUploadMaxMB:    v.GetInt("containers.volume_upload_max_mb"),
		AutoMigrate:          v.GetBool("auto_migrate"),
		DefaultLLMModel:      v.GetString("llm.default_model"),
		RoomParallel:         v.GetInt("llm.room_parallel"),
		AnthropicAPIKey:      v.GetString("llm.anthropic_api_key"),
		OpenAIAPIKey:         v.GetString("llm.openai_api_key"),
		OpenAIBaseURL:        v.GetString("llm.openai_base_url"),
		OllamaBaseURL:        strings.TrimRight(v.GetString("llm.ollama_base_url"), "/"),
		NvidiaAPIKey:         v.GetString("llm.nvidia_api_key"),
		File:                 v.ConfigFileUsed(),
		TLSCertFile:          v.GetString("tls.cert_file"),
		TLSKeyFile:           v.GetString("tls.key_file"),
		HTTPAddr:             strings.TrimSpace(v.GetString("http_addr")),
		HTTPSAddr:            strings.TrimSpace(v.GetString("https_addr")),
		PublicHost:           strings.TrimSuffix(strings.ToLower(strings.TrimSpace(v.GetString("public_host"))), "."),
		ACMEEnabled:          v.GetBool("acme.enabled"),
		ACMEEmail:            strings.TrimSpace(v.GetString("acme.email")),
		ACMEDirectory:        strings.TrimSpace(v.GetString("acme.directory")),
		MCPEnabled:           v.GetBool("mcp.enabled"),
		TrustedProxies:       list(v.GetStringSlice("trusted_proxies")),
		MCPAllowedOrigins:    list(v.GetStringSlice("mcp.allowed_origins")),
		OutboundAllowPrivate: v.GetBool("outbound.allow_private"),
		OutboundAllow:        list(v.GetStringSlice("outbound.allow")),
		BackupSchedule:       strings.TrimSpace(v.GetString("backup.schedule")),
		ManifestsDir:         strings.TrimSpace(v.GetString("manifests.dir")),
		CtlFile:              v.GetBool("ctl_file"),
		LegalOperator:        strings.TrimSpace(v.GetString("legal.operator")),
		LegalContact:         strings.TrimSpace(v.GetString("legal.contact")),
		BackupKeep:           v.GetInt("backup.keep"),
		BackupDir:            strings.TrimSpace(v.GetString("backup.dir")),
		BackupVolumes:        v.GetBool("backup.volumes"),
		BuildContextMaxMB:    v.GetInt("containers.build_context_max_mb"),
	}
	switch strings.ToLower(cfg.ManifestsDir) {
	case "":
		cfg.ManifestsDir = filepath.Join(cfg.DataDir, "manifests")
	case "off", "false", "none", "-":
		cfg.ManifestsDir = ""
	}
	if cfg.BackupDir == "" {
		cfg.BackupDir = filepath.Join(cfg.DataDir, "backups")
	}
	if cfg.BackupKeep <= 0 {
		cfg.BackupKeep = 7
	}
	if err := v.UnmarshalKey("code_runtimes", &cfg.CodeRuntimes); err != nil {
		cfg.CodeRuntimesErr = err
	}
	cfg.AllowedEnvVars = list(v.GetStringSlice("allowed_env"))
	_, inEnv := os.LookupEnv("CAPIVARAFLOW_SECURE_COOKIES")
	cfg.SecureCookiesSet = v.InConfig("secure_cookies") || inEnv
	if cfg.TLSCertFile != "" {
		cfg.SecureCookies = true
	}
	// Automatic HTTPS needs public listeners: the standard ports unless set.
	if cfg.ACMEEnabled && cfg.HTTPAddr == "" && cfg.HTTPSAddr == "" {
		cfg.HTTPAddr, cfg.HTTPSAddr = ":80", ":443"
	}
	// The low threshold sits below the high one (else every check would
	// remove one image and stop).
	if cfg.ImageGCHigh > 100 {
		cfg.ImageGCHigh = 100
	}
	if cfg.ImageGCHigh > 0 && (cfg.ImageGCLow <= 0 || cfg.ImageGCLow >= cfg.ImageGCHigh) {
		cfg.ImageGCLow = max(cfg.ImageGCHigh-5, 1)
	}
	if cfg.Workers <= 0 {
		cfg.Workers = 8
	}
	if cfg.ExecTimeout <= 0 {
		cfg.ExecTimeout = 30 * time.Minute
	}
	if cfg.ExecRetentionDays <= 0 {
		cfg.ExecRetentionDays = 30
	}
	if cfg.AccessLogDays <= 0 {
		cfg.AccessLogDays = 14
	}
	if cfg.DataDir == "" {
		cfg.DataDir, cfg.DataDirLegacy = defaultDataDir(os.Geteuid(), os.UserHomeDir, fileExists)
	}
	if cfg.DBDSN == "" && cfg.DBDriver == "sqlite" {
		cfg.DBDSN = "file:" + filepath.Join(cfg.DataDir, "capivaraflow.db") +
			"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)"
	}
	return cfg
}

// list accepts a YAML list or a comma-separated environment value.
func list(in []string) []string {
	var out []string
	for _, s := range in {
		for _, p := range strings.Split(s, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

// defaultDataDir is where a server keeps its data when data_dir is not set:
// /opt/capivaraflow/data for root (where capi local install puts everything),
// ~/.capivaraflow/data for anyone else (beside ~/.capivaraflow/bin, where
// install.sh puts capi). A server of an older release used ./data; when that
// folder holds a database and the new place does not, it stays there
// (legacy true), so no one starts on an empty server after an update.
func defaultDataDir(euid int, home func() (string, error), exists func(string) bool) (dir string, legacy bool) {
	dir = "/opt/capivaraflow/data"
	if euid != 0 {
		h, err := home()
		if err != nil || h == "" {
			return "data", false
		}
		dir = filepath.Join(h, ".capivaraflow", "data")
	}
	if !exists(filepath.Join(dir, "capivaraflow.db")) && exists(filepath.Join("data", "capivaraflow.db")) {
		return "data", true
	}
	return dir, false
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
