package update

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Machine says where to look for a capivaraflow server on this machine. The
// zero value is not useful: start from ThisMachine, which tests replace.
type Machine struct {
	// Executable is the running binary, symlinks resolved.
	Executable string
	// ServiceBinary is the binary the service runs (/opt/capivaraflow/bin/capi).
	ServiceBinary string
	// Units are the systemd unit files of a capivaraflow service.
	Units []string
	// DataDirs are folders a server on this machine keeps its database in.
	DataDirs []string
}

// ThisMachine is the layout capi local install creates, plus the
// data_dir named by CAPIVARAFLOW_DATA_DIR and, for a binary under /opt, the
// one beside it (PREFIX/bin/capi and PREFIX/data).
func ThisMachine() Machine {
	m := Machine{
		ServiceBinary: "/opt/capivaraflow/bin/capi",
		Units:         []string{"/etc/systemd/system/capivaraflow.service", "/lib/systemd/system/capivaraflow.service", "/usr/lib/systemd/system/capivaraflow.service"},
		DataDirs:      []string{"/opt/capivaraflow/data"},
	}
	if exe, err := os.Executable(); err == nil {
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
		m.Executable = exe
		// A server installed for everyone keeps its data beside its binary.
		// A person's own ~/.capivaraflow/data does not make the machine a
		// server: self-update replaces the file and that server picks the new
		// version up when it is started again.
		if strings.HasPrefix(exe, "/opt/") {
			m.DataDirs = append(m.DataDirs, filepath.Join(filepath.Dir(filepath.Dir(exe)), "data"))
		}
	}
	if d := os.Getenv("CAPIVARAFLOW_DATA_DIR"); d != "" {
		m.DataDirs = append(m.DataDirs, d)
	}
	return m
}

// IsServer reports whether this machine runs a capivaraflow server, and why:
// the running binary is the service's, a capivaraflow service unit is
// installed, or a server's database is in one of the data folders. A file
// that exists but cannot be read (the service's 0700 data_dir) still counts.
func (m Machine) IsServer() (bool, string) {
	if m.Executable != "" && m.ServiceBinary != "" && filepath.Clean(m.Executable) == filepath.Clean(m.ServiceBinary) {
		return true, "this capi is the service's binary " + m.ServiceBinary
	}
	for _, u := range m.Units {
		if exists(u) {
			return true, "the service unit " + u + " is installed"
		}
	}
	for _, d := range m.DataDirs {
		if exists(filepath.Join(d, "capivaraflow.db")) {
			return true, "a server's database is in " + d
		}
	}
	return false, ""
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil || errors.Is(err, fs.ErrPermission)
}
