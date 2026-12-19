// Package service installs capivaraflow as a systemd service under one folder,
// /opt/capivaraflow, and manages it (capi local ...). It replaces what the
// install script used to do in bash: the script now only puts the binary on
// the machine, and the binary sets up the service, so a laptop that only
// needs capi gets no service, and the unit always matches the binary.
package service

import (
	"bytes"
	"net"
	"strings"
	"text/template"
)

// Layout is where everything lives. Deleting Prefix (plus the units, the key
// and the user, which uninstall --purge does) removes capivaraflow completely.
type Layout struct {
	Prefix string // /opt/capivaraflow
	User   string // the service's system user
	Units  string // /etc/systemd/system
	Link   string // /usr/local/bin/capi, the one file outside Prefix on the PATH
}

// Default is the layout install.sh has always used.
var Default = Layout{Prefix: "/opt/capivaraflow", User: "capivaraflow", Units: "/etc/systemd/system", Link: "/usr/local/bin/capi"}

func (l Layout) Bin() string           { return l.Prefix + "/bin/capi" }
func (l Layout) Config() string        { return l.Prefix + "/config.yaml" }
func (l Layout) EnvFile() string       { return l.Prefix + "/capivaraflow.env" }
func (l Layout) Data() string          { return l.Prefix + "/data" }
func (l Layout) Home() string          { return l.Prefix + "/home" }
func (l Layout) UpdateRequest() string { return l.Data() + "/update/request" }
func (l Layout) Unit() string          { return l.Units + "/capivaraflow.service" }
func (l Layout) UpdatePath() string    { return l.Units + "/capivaraflow-update.path" }
func (l Layout) Socket() string        { return l.Units + "/capivaraflow.socket" }
func (l Layout) UpdateUnit() string    { return l.Units + "/capivaraflow-update.service" }

// Master key locations: encrypted by systemd-creds, or root-only on systemd
// older than 250.
const (
	KeyEncrypted = "/etc/credstore.encrypted/capivaraflow.master_key"
	KeyPlain     = "/etc/credstore/capivaraflow.master_key"
	AppArmor     = "/etc/apparmor.d/opt.capivaraflow.bin.capivaraflow"
	// OldProfile put /opt/capivaraflow/bin on the PATH before the /usr/local/bin link.
	OldProfile = "/etc/profile.d/capivaraflow.sh"
)

const capOn = "AmbientCapabilities=CAP_NET_BIND_SERVICE"

type unitData struct {
	Layout
	KeyLine, CapLine string
}

var unitTmpl = template.Must(template.New("unit").Parse(`[Unit]
Description=capivaraflow automation platform
Documentation=https://github.com/iagobragadasilva/capivaraflow
After=network-online.target capivaraflow.socket
Wants=network-online.target capivaraflow.socket

[Service]
Type=simple
User={{.User}}
Group={{.User}}
WorkingDirectory={{.Prefix}}
Environment=HOME={{.Home}}
Environment=CAPIVARAFLOW_MASTER_KEY_FILE=%d/master_key
# Updates approved in the app are written here and installed by capivaraflow-update.
Environment=CAPIVARAFLOW_UPDATE_REQUEST_FILE={{.UpdateRequest}}
# Secrets and overrides (CAPIVARAFLOW_*), kept out of config.yaml.
EnvironmentFile=-{{.EnvFile}}
{{.KeyLine}}
ExecStart={{.Bin}} local run --config {{.Config}}
Restart=on-failure
RestartSec=3
# Containers outlive capivaraflow restarts and upgrades and are adopted again, as with
# containerd: stopping the service stops only capivaraflow itself.
KillMode=process
# On stop capivaraflow first lets running executions finish (exec.drain_timeout,
# 10 minutes unless changed); this is the most systemd waits for that.
TimeoutStopSec=900
# Lets capivaraflow enforce container memory, CPU and process limits (cgroup v2).
Delegate=yes
LimitNOFILE=65536
# Only this capability, and only to bind the public ports for routes; the
# service still runs as {{.User}}.
{{.CapLine}}
# Hardening that leaves rootless containers working: they need user namespaces and
# mounts (so no RestrictNamespaces or SystemCallFilter), and the setuid helpers
# newuidmap/newgidmap to give containers their range of users (so no
# NoNewPrivileges, as with rootless Podman).
PrivateTmp=yes
ProtectSystem=full
ProtectHome=yes
ReadWritePaths={{.Data}} {{.Home}}

[Install]
WantedBy=multi-user.target
`))

var updatePathTmpl = template.Must(template.New("path").Parse(`[Unit]
Description=Install capivaraflow updates approved in the app

[Path]
PathExists={{.UpdateRequest}}
Unit=capivaraflow-update.service

[Install]
WantedBy=multi-user.target
`))

// The service user cannot replace its own binary: the app writes the approved
// version to UpdateRequest, and this root unit installs it.
var updateUnitTmpl = template.Must(template.New("update").Parse(`[Unit]
Description=Install an capi local recover approved in the app
After=network-online.target
Wants=network-online.target

[Service]
Type=oneshot
ExecStart={{.Bin}} local recover --config {{.Config}} --request {{.UpdateRequest}} --restart capivaraflow.service
NoNewPrivileges=yes
PrivateTmp=yes
ProtectSystem=full
ProtectHome=yes
`))

var appArmorTmpl = template.Must(template.New("apparmor").Parse(`# Lets capivaraflow's built-in container engine create user namespaces.
abi <abi/4.0>,
include <tunables/global>

profile capivaraflow {{.Bin}} flags=(unconfined) {
  userns,
  include if exists <local/capivaraflow>
}
`))

func render(t *template.Template, d any) []byte {
	var b bytes.Buffer
	if err := t.Execute(&b, d); err != nil {
		panic(err) // the templates are fixed; a failure is a bug
	}
	return b.Bytes()
}

// Unit renders capivaraflow.service. encrypted says where the master key is;
// publicPorts grants binding :80/:443.
func (l Layout) UnitFile(encrypted, publicPorts bool) []byte {
	d := unitData{Layout: l, KeyLine: "LoadCredential=master_key:" + KeyPlain,
		CapLine: "# " + capOn + "   (capi local install --public-ports to listen on :80/:443)"}
	if encrypted {
		d.KeyLine = "LoadCredentialEncrypted=master_key:" + KeyEncrypted
	}
	if publicPorts {
		d.CapLine = capOn
	}
	return render(unitTmpl, d)
}

// The ports belong to this unit, not to the service: while capivaraflow
// restarts (an update) they stay open, and whoever connects in those
// seconds waits for the new process instead of being refused.
var socketTmpl = template.Must(template.New("socket").Parse(`[Unit]
Description=capivaraflow ports, kept open across restarts

[Socket]
{{range .Listen}}ListenStream={{.}}
{{end}}Backlog=4096
NoDelay=yes

[Install]
WantedBy=sockets.target
`))

// SocketFile renders capivaraflow.socket for the addresses capivaraflow
// listens on ("host:port" or ":port").
func (l Layout) SocketFile(addrs []string) []byte {
	var listen []string
	for _, a := range addrs {
		host, port, err := net.SplitHostPort(a)
		if err != nil || port == "" {
			continue
		}
		switch {
		case host == "":
			listen = append(listen, port)
		case strings.Contains(host, ":"):
			listen = append(listen, "["+host+"]:"+port)
		default:
			listen = append(listen, host+":"+port)
		}
	}
	return render(socketTmpl, struct{ Listen []string }{listen})
}

func (l Layout) UpdatePathFile() []byte { return render(updatePathTmpl, l) }
func (l Layout) UpdateUnitFile() []byte { return render(updateUnitTmpl, l) }
func (l Layout) AppArmorFile() []byte   { return render(appArmorTmpl, l) }

// HasPublicPorts reports whether an installed unit already grants the
// capability, so later installs keep it without --public-ports.
func HasPublicPorts(unit []byte) bool {
	for _, line := range bytes.Split(unit, []byte("\n")) {
		if string(bytes.TrimSpace(line)) == capOn {
			return true
		}
	}
	return false
}

// EnvTemplate is written once to capivaraflow.env.
const EnvTemplate = `# Secrets for capivaraflow, read by the systemd service. One VARIABLE=value per line.
# Any setting of config.yaml works here as CAPIVARAFLOW_ + the key in upper case with
# "." as "_", and wins over the file. After editing: sudo capi local restart
#
# ANTHROPIC_API_KEY=
# OPENAI_API_KEY=
# CAPIVARAFLOW_DB_DSN=postgres://capivaraflow:password@db.example.com:5432/capivaraflow
#
# The master key is not set here: it is kept encrypted by systemd-creds.
`
