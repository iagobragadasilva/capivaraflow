package app

import (
	"errors"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
)

// A refused low port names the command that grants it (a reinstall without
// --public-ports left a server failing on :443 with no hint how to fix it).
func TestListenErrorNamesTheFix(t *testing.T) {
	refused := &net.OpError{Op: "listen", Net: "tcp", Err: os.NewSyscallError("bind", syscall.EACCES)}
	err := listenError(":443", refused)
	if !strings.Contains(err.Error(), "sudo capi local install --public-ports") {
		t.Fatalf("no fix in %q", err)
	}
	if !errors.Is(err, syscall.EACCES) {
		t.Fatal("the cause is lost")
	}
	other := listenError(":8443", errors.New("address already in use"))
	if strings.Contains(other.Error(), "public-ports") {
		t.Fatalf("other errors get no permission hint: %q", other)
	}
}

// A public listener that cannot bind reports the address and the cause.
func TestListenPublicReportsBindFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	addr := ln.Addr().String() // taken: the second bind fails
	if _, err := (&App{}).listenPublic(addr, nil, nil); err == nil || !strings.Contains(err.Error(), "listen on "+addr) {
		t.Fatalf("want a bind error naming %s, got %v", addr, err)
	}
}
