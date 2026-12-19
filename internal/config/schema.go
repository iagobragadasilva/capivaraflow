package config

import (
	"bytes"
	"capivaraflow/internal/netguard"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/viper"
	"go.yaml.in/yaml/v3"
)

// Key describes one configuration key: the single source of the defaults,
// the generated example file (`capi local config example`) and validation.
type Key struct {
	Name    string   // dotted path, e.g. db.dsn
	Default any      // string, int, bool or []string
	Help    string   // one line, shown as a comment above the key
	Values  []string // allowed values, when the key is an enumeration
	Kind    string   // "duration", "port" or "netlist" (CIDR ranges, addresses, host names) for extra validation
	Secret  bool     // masked by `config show`, never written by `config init`
}

// Sections titles the top-level groups in the generated file, in order.
var sections = []struct{ prefix, title string }{
	{"", "Server"},
	{"tls", "HTTPS. With a certificate and key capivaraflow serves HTTPS itself; behind a reverse proxy leave them empty and set secure_cookies"},
	{"routes", "Routes: the access log of every request that comes in through one"},
	{"acme", "Automatic HTTPS for routes: certificates from an ACME CA (Let's Encrypt by default) for the domains of routes with tls auto, served on https_addr"},
	{"db", "Database"},
	{"log", "Logs"},
	{"containers", "Built-in container engine: unused images are removed when the disk holding data_dir/containers fills up; files uploaded into volumes"},
	{"exec", "Workflow executions"},
	{"llm", "AI models from the environment (providers can also be added in Settings, encrypted in the database)"},
	{"mcp", "MCP server for external AI agents (Claude Code, Codex, OpenCode...) at /mcp, authenticated with API keys (made by hand or by MCP sign-in)"},
	{"manifests", "A folder of YAML files (workflows, apps, tables and infrastructure resources) applied automatically when they change"},
	{"backup", "Backups of the whole server (database, users' tables, volumes, certificates, modules) on a schedule; restore with capi local restore"},
	{"legal", "Who runs this server, shown in its terms of use and privacy notice (the pages at /legal/terms and /legal/privacy)"},
	{"outbound", "Outbound connections that workflows, the assistant, providers and connections make (HTTP steps, feeds, models, mail, SSH, databases, Docker hosts). Loopback, link-local (cloud metadata) and multicast addresses are refused unless listed in allow, private ranges unless allow_private is on; see docs/security.md"},
	{"update", "New releases, looked up on GitHub twice a day; an administrator approves each update in Settings, or lets them install at a time of day (update.auto)"},
}

// Keys lists every configuration key with its default.
var Keys = []Key{
	{Name: "address", Default: "127.0.0.1", Help: "address to listen on (0.0.0.0 for every interface)"},
	{Name: "port", Default: "7731", Help: "port to listen on", Kind: "port"},
	{Name: "http_addr", Default: "", Help: "public HTTP listener for routes, e.g. :80: ACME challenges, redirects to HTTPS and routes with tls off (empty: none; :80 when acme.enabled)"},
	{Name: "https_addr", Default: "", Help: "public HTTPS listener for routes, e.g. :443 (empty: none; :443 when acme.enabled). Ports below 1024 need CAP_NET_BIND_SERVICE: sudo capi local install --public-ports"},
	{Name: "public_host", Default: "", Help: "capivaraflow's own domain on the public listeners (gets a certificate like a route); empty keeps capivaraflow's pages off them"},
	{Name: "data_dir", Default: "", Help: "database (SQLite), files, images and containers; empty: /opt/capivaraflow/data for root, ~/.capivaraflow/data for anyone else"},
	{Name: "master_key_file", Default: "", Help: "file holding the master key; the key itself never goes in this file (or set CAPIVARAFLOW_MASTER_KEY)"},
	{Name: "workers", Default: 8, Help: "workflow steps run at the same time"},
	{Name: "secure_cookies", Default: false, Help: "mark session cookies Secure (and send HSTS); on automatically when tls is set, and for requests to public_host when not set here; set true behind an HTTPS proxy, false if public_host is served over plain HTTP"},
	{Name: "auto_migrate", Default: true, Help: "apply database migrations on start"},
	{Name: "docker_host", Default: "unix:///var/run/docker.sock", Help: "Docker daemon address, used when container_engine is docker (or auto without the built-in engine)"},
	{Name: "container_engine", Default: "auto", Help: "engine for capivaraflow's own containers; auto uses the built-in one when the kernel allows it", Values: []string{"auto", "builtin", "docker", "off"}},
	{Name: "allowed_env", Default: []string{}, Help: "host environment variables workflows may read as $env"},

	{Name: "ctl_file", Default: true, Help: "write data_dir/ctl.yaml, an administrator's API key for capi on this machine (used without logging in, like k3s.yaml); false removes nothing, revoke the key in Settings"},
	{Name: "manifests.dir", Default: "", Help: "folder whose YAML files are applied when they change (empty: data_dir/manifests; off turns it off); files in a subfolder go to the workspace of that name"},
	{Name: "backup.schedule", Default: "0 3 * * *", Help: "when to make a backup (cron: minute hour day month weekday, server time); empty turns scheduled backups off. Only what a new server starts with: Settings > Backups or capi admin backup settings change it afterwards"},
	{Name: "backup.keep", Default: 7, Help: "backups kept; older ones are deleted after each new one (a new server's starting value, as backup.schedule)"},
	{Name: "backup.dir", Default: "", Help: "folder for backups (empty: data_dir/backups); another disk is safer"},
	{Name: "backup.volumes", Default: true, Help: "include the files of named volumes (applications' and jobs' data)"},

	{Name: "tls.cert_file", Default: "", Help: "PEM certificate (full chain)"},
	{Name: "tls.key_file", Default: "", Help: "PEM private key"},

	{Name: "routes.access_log_days", Default: 14, Help: "days the access log of routes (every request that came in through one) is kept"},
	{Name: "routes.tcp_ports", Default: "30000-30999", Help: "server ports tcp routes may take (a range like 30000-30999; empty: no tcp routes). A firewall may still need to let them in"},
	{Name: "routes.tcp_host", Default: "", Help: "address the ports of tcp routes listen on (empty: every address; 127.0.0.1: this machine only)"},

	{Name: "acme.enabled", Default: false, Help: "request certificates automatically; turning it on accepts the CA's subscriber agreement"},
	{Name: "acme.email", Default: "", Help: "contact for the CA account (expiry and policy notices), optional"},
	{Name: "acme.directory", Default: "https://acme-v02.api.letsencrypt.org/directory", Help: "ACME directory; try https://acme-staging-v02.api.letsencrypt.org/directory first (untrusted certificates, high rate limits)"},

	{Name: "db.driver", Default: "sqlite", Help: "database engine", Values: []string{"sqlite", "postgres", "mysql"}},
	{Name: "db.dsn", Default: "", Help: "connection string; empty uses data_dir/capivaraflow.db. postgres://user:pass@host:5432/capivaraflow or user:pass@tcp(host:3306)/capivaraflow?parseTime=true", Secret: true},

	{Name: "log.format", Default: "text", Help: "log format", Values: []string{"text", "json"}},
	{Name: "log.level", Default: "info", Help: "lowest level logged", Values: []string{"debug", "info", "warn", "error"}},

	{Name: "containers.image_gc_high", Default: 85, Help: "disk use (percent) at which unused images are removed, least recently used first; 0 turns it off"},
	{Name: "containers.image_gc_low", Default: 80, Help: "disk use (percent) the removal brings it below"},
	{Name: "containers.image_gc_interval", Default: "5m", Help: "how often the disk is checked (it is also checked before each image download)", Kind: "duration"},

	{Name: "containers.volume_upload_max_mb", Default: 512, Help: "largest file one upload may write into a volume (API, capi infra volume cp, the Infrastructure page), in MB"},
	{Name: "containers.build_context_max_mb", Default: 1024, Help: "largest build context an image build may upload (capi infra image build), and the most its files may add up to once unpacked, in MB"},

	{Name: "exec.timeout", Default: "30m", Help: "longest a workflow execution may run", Kind: "duration"},
	{Name: "exec.retention_days", Default: 30, Help: "days execution history is kept"},
	{Name: "exec.drain_timeout", Default: "10m", Help: "when the server is asked to stop (a restart, an update): how long it waits for running executions and assistant answers to finish before cutting them; 0 stops at once", Kind: "duration"},

	{Name: "llm.default_model", Default: "", Help: "model the assistant uses when none is chosen, e.g. claude-sonnet-5-5"},
	{Name: "llm.anthropic_api_key", Default: "", Help: "or ANTHROPIC_API_KEY; prefer the environment file for keys", Secret: true},
	{Name: "llm.openai_api_key", Default: "", Help: "or OPENAI_API_KEY", Secret: true},
	{Name: "llm.openai_base_url", Default: "https://api.openai.com/v1", Help: "any OpenAI-compatible endpoint"},
	{Name: "llm.ollama_base_url", Default: "", Help: "e.g. http://localhost:11434 (loopback must then be in outbound.allow, e.g. [127.0.0.1/32])"},
	{Name: "llm.room_parallel", Default: 2, Help: "agent rooms: how many agents on hosted APIs (Anthropic, OpenAI, NVIDIA) answer at once in a round; agents on local servers and CLI tools always answer one at a time"},
	{Name: "llm.nvidia_api_key", Default: "", Help: "or NVIDIA_API_KEY (build.nvidia.com)", Secret: true},

	{Name: "mcp.enabled", Default: true, Help: "serve the MCP endpoint and MCP sign-in; each agent needs an API key with the mcp scope, made in Settings or by signing in through the browser"},
	{Name: "trusted_proxies", Default: []string{}, Help: "addresses or CIDR ranges of reverse proxies in front of capivaraflow whose X-Forwarded-For is believed; everyone else's is ignored. A proxy on this machine counts only when listed (127.0.0.1, ::1)"},
	{Name: "legal.operator", Default: "", Help: "the person or company that runs this server and answers for its users' data"},
	{Name: "legal.contact", Default: "", Help: "where users write about their data or the terms: an e-mail address or a page"},
	{Name: "mcp.allowed_origins", Default: []string{}, Help: "browser origins allowed to call /mcp (empty: none; agents send no Origin)"},

	{Name: "outbound.allow_private", Default: false, Help: "let outbound connections reach private ranges (10/8, 172.16/12, 192.168/16, fc00::/7, 100.64/10): servers on the LAN"},
	{Name: "outbound.allow", Default: []string{}, Help: "CIDR ranges, addresses or host names always allowed, even loopback, e.g. [127.0.0.1/32] for a model server on this machine or [192.168.1.20] for a LAN Jenkins", Kind: "netlist"},

	{Name: "update.check", Default: true, Help: "look up new releases"},
	{Name: "update.repository", Default: "iagobragadasilva/capivaraflow", Help: "GitHub repository releases come from"},
	{Name: "update.request_file", Default: "", Help: "set by the installer: where the app asks the root updater for a version"},
	{Name: "update.api_url", Default: "https://api.github.com", Help: "a mirror or GitHub Enterprise serving the same paths can stand in"},
	{Name: "update.download_url", Default: "https://github.com", Help: "where release files are downloaded from"},
	{Name: "update.auto", Default: "notify", Help: "notify: say a new release exists and let an administrator install it; auto: install it on update.auto_schedule, or every day at update.auto_at (needs the server installed as a service). What is chosen in Settings > Updates or through the API wins over this"},
	{Name: "update.auto_schedule", Default: "", Help: "when update.auto installs a new release: a cron line of 5 fields, server-local (for example \"0 4 * * 1-5\" is weekdays at 04:00). Empty: every day at update.auto_at"},
	{Name: "update.auto_at", Default: "04:00", Help: "time of day (HH:MM, server-local) when update.auto installs a new release, while update.auto_schedule is empty"},
}

// freeformKeys may hold anything (validated where they are used).
var freeformKeys = map[string]bool{"code_runtimes": true}

// KeyByName finds a key.
func KeyByName(name string) (Key, bool) {
	for _, k := range Keys {
		if k.Name == name {
			return k, true
		}
	}
	return Key{}, false
}

// EnvName is the environment variable of a key (db.dsn -> CAPIVARAFLOW_DB_DSN).
func EnvName(key string) string {
	return "CAPIVARAFLOW_" + strings.ToUpper(strings.ReplaceAll(key, ".", "_"))
}

func section(name string) string {
	if i := strings.IndexByte(name, '.'); i > 0 {
		return name[:i]
	}
	return ""
}

func yamlScalar(v any) string {
	switch t := v.(type) {
	case []string:
		if len(t) == 0 {
			return "[]"
		}
		return "[" + strings.Join(quoteAll(t), ", ") + "]"
	case []any:
		s := make([]string, len(t))
		for i, x := range t {
			s[i] = fmt.Sprint(x)
		}
		return yamlScalar(s)
	case string:
		b, _ := yaml.Marshal(t)
		out := strings.TrimSpace(string(b))
		if t == "" {
			return `""`
		}
		// Quote values YAML would read as another type (port numbers, booleans).
		if _, err := strconv.ParseFloat(t, 64); err == nil {
			return strconv.Quote(t)
		}
		return out
	default:
		return fmt.Sprint(t)
	}
}

func quoteAll(s []string) []string {
	out := make([]string, len(s))
	for i, x := range s {
		out[i] = yamlScalar(x)
	}
	return out
}

// Template renders a commented configuration file. value gives each key's
// value (defaults for the example, effective values for `config init`);
// secret keys are always written empty.
func Template(value func(Key) any) []byte {
	var b bytes.Buffer
	b.WriteString(`# capivaraflow configuration (generated by "capi local config example").
#
# Every key can also be an environment variable: CAPIVARAFLOW_ + the key in upper
# case with "." as "_" (db.dsn -> CAPIVARAFLOW_DB_DSN). Precedence: flags >
# environment > this file > defaults. Check it with "capi local config validate"
# and see what is in effect with "capi local config show".
#
# Keep secrets (API keys, database passwords) out of this file: put them in the
# environment file (/opt/capivaraflow/capivaraflow.env when installed as a service).
# The master key is never read from here.
`)
	for _, s := range sections {
		b.WriteString("\n# " + s.title + "\n")
		indent := ""
		if s.prefix != "" {
			b.WriteString(s.prefix + ":\n")
			indent = "  "
		}
		for _, k := range Keys {
			if section(k.Name) != s.prefix {
				continue
			}
			name := strings.TrimPrefix(k.Name, s.prefix+".")
			if s.prefix == "" {
				name = k.Name
			}
			help := k.Help
			if len(k.Values) > 0 {
				help += ": " + strings.Join(k.Values, " | ")
			}
			v := value(k)
			if k.Secret {
				v = ""
			}
			fmt.Fprintf(&b, "%s# %s\n%s%s: %s\n", indent, help, indent, name, yamlScalar(v))
		}
	}
	b.WriteString(`
# Extra languages for the Code step, each run in a container image:
# code_runtimes:
#   - id: ruby
#     label: Ruby
#     image: docker.io/library/ruby:3-alpine
#     file: main.rb
#     cmd: ["ruby", "{file}"]
`)
	return b.Bytes()
}

// Example is the configuration file with every default.
func Example() []byte { return Template(func(k Key) any { return k.Default }) }

// Effective returns the value of every key in v, with secrets masked.
func Effective(v *viper.Viper) map[string]any {
	out := map[string]any{}
	for _, k := range Keys {
		val := v.Get(k.Name)
		if k.Secret && fmt.Sprint(val) != "" {
			val = "********"
		}
		out[k.Name] = val
	}
	return out
}

// Nested turns dotted keys into nested maps, for YAML and JSON output.
func Nested(flat map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range flat {
		parts := strings.Split(k, ".")
		m := out
		for _, p := range parts[:len(parts)-1] {
			sub, ok := m[p].(map[string]any)
			if !ok {
				sub = map[string]any{}
				m[p] = sub
			}
			m = sub
		}
		m[parts[len(parts)-1]] = v
	}
	return out
}

// Problem is one finding of Validate.
type Problem struct {
	Line    int
	Key     string
	Message string
	Warning bool // unknown keys are warnings: the file still loads
}

func (p Problem) String() string {
	loc := p.Key
	if p.Line > 0 {
		loc = fmt.Sprintf("line %d: %s", p.Line, p.Key)
	}
	return loc + ": " + p.Message
}

// Validate checks a YAML configuration file: syntax, unknown keys (with a
// suggestion), types and allowed values.
func Validate(data []byte) []Problem {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return []Problem{{Key: "file", Message: err.Error()}}
	}
	if len(root.Content) == 0 {
		return nil
	}
	var probs []Problem
	var walk func(n *yaml.Node, prefix string)
	walk = func(n *yaml.Node, prefix string) {
		if n.Kind != yaml.MappingNode {
			probs = append(probs, Problem{Line: n.Line, Key: strings.TrimSuffix(prefix, "."), Message: "expected a mapping of keys"})
			return
		}
		for i := 0; i+1 < len(n.Content); i += 2 {
			kn, vn := n.Content[i], n.Content[i+1]
			name := prefix + kn.Value
			if freeformKeys[name] {
				continue
			}
			if isSection(name) {
				if vn.Kind == yaml.MappingNode || (vn.Kind == yaml.ScalarNode && vn.Tag == "!!null") {
					if vn.Kind == yaml.MappingNode {
						walk(vn, name+".")
					}
					continue
				}
			}
			k, ok := KeyByName(name)
			if !ok {
				msg := "unknown key"
				if s := suggest(name); s != "" {
					msg += fmt.Sprintf("; did you mean %q?", s)
				}
				probs = append(probs, Problem{Line: kn.Line, Key: name, Message: msg, Warning: true})
				continue
			}
			if msg := checkValue(k, vn); msg != "" {
				probs = append(probs, Problem{Line: vn.Line, Key: name, Message: msg})
			}
		}
	}
	walk(root.Content[0], "")
	sort.SliceStable(probs, func(i, j int) bool { return probs[i].Line < probs[j].Line })
	return probs
}

func isSection(name string) bool {
	for _, s := range sections {
		if s.prefix != "" && s.prefix == name {
			return true
		}
	}
	return false
}

func checkValue(k Key, n *yaml.Node) string {
	if _, isList := k.Default.([]string); isList {
		if n.Kind == yaml.SequenceNode || (n.Kind == yaml.ScalarNode && n.Tag != "!!map") {
			if k.Kind == "netlist" {
				var items []string
				if n.Kind == yaml.SequenceNode {
					for _, c := range n.Content {
						items = append(items, c.Value)
					}
				} else {
					items = strings.Split(n.Value, ",")
				}
				if err := netguard.Validate(items); err != nil {
					return err.Error()
				}
			}
			return ""
		}
		return "expected a list"
	}
	if n.Kind != yaml.ScalarNode {
		return "expected a single value"
	}
	v := n.Value
	switch k.Default.(type) {
	case bool:
		if _, err := strconv.ParseBool(v); err != nil {
			return fmt.Sprintf("expected true or false, got %q", v)
		}
	case int:
		if _, err := strconv.Atoi(v); err != nil {
			return fmt.Sprintf("expected a whole number, got %q", v)
		}
	}
	switch k.Kind {
	case "duration":
		if _, err := time.ParseDuration(v); err != nil {
			return fmt.Sprintf("expected a duration such as 30m or 2h, got %q", v)
		}
	case "port":
		if p, err := strconv.Atoi(v); err != nil || p < 1 || p > 65535 {
			return fmt.Sprintf("expected a port between 1 and 65535, got %q", v)
		}
	}
	if len(k.Values) > 0 {
		for _, a := range k.Values {
			if strings.EqualFold(a, v) {
				return ""
			}
		}
		return fmt.Sprintf("must be one of %s, got %q", strings.Join(k.Values, ", "), v)
	}
	return ""
}

// suggest finds the closest known key, for typos.
func suggest(name string) string {
	best, bestD := "", 4
	for _, k := range Keys {
		if d := distance(name, k.Name); d < bestD {
			best, bestD = k.Name, d
		}
	}
	return best
}

func distance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			c := 1
			if a[i-1] == b[j-1] {
				c = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+c)
		}
		prev = cur
	}
	return prev[len(b)]
}
