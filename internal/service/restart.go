package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// What RestartNow uses of the machine, replaced in tests.
var (
	systemctlOut = func(ctx context.Context, args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, "systemctl", args...).Output()
		return strings.TrimSpace(string(out)), err
	}
	stopPID    = func(pid int) error { return syscall.Kill(pid, syscall.SIGTERM) }
	pollEvery  = 250 * time.Millisecond
	systemdRun = HasSystemd
)

const unit = "capivaraflow.service"

// RestartNow restarts capivaraflow without letting running executions and
// assistant answers finish first. A restart (systemctl's) asks the server to
// stop, and it waits for what runs, up to exec.drain_timeout; a second
// request to stop ends that wait, so once the server says it is draining it
// gets one. A server that is already restarting gets it at once. Then it
// waits until capivaraflow answers at base again.
func RestartNow(ctx context.Context, base string, wait time.Duration, out io.Writer) error {
	if !systemdRun() {
		return ErrNoSystemd
	}
	pid, _ := strconv.Atoi(show(ctx, "MainPID"))
	if show(ctx, "ActiveState") != "deactivating" {
		if _, err := systemctlOut(ctx, "restart", "--no-block", unit); err != nil {
			return fmt.Errorf("systemctl restart: %w", err)
		}
	}
	if pid > 0 {
		// Until the old process is gone: stop it as soon as it drains.
		cut := false
		for deadline := time.Now().Add(wait); time.Now().Before(deadline); {
			if cur, _ := strconv.Atoi(show(ctx, "MainPID")); cur != pid {
				break
			}
			if !cut && HealthStatus(ctx, base) == "draining" {
				if err := stopPID(pid); err != nil {
					return fmt.Errorf("stopping capivaraflow (pid %d): %w", pid, err)
				}
				fmt.Fprintln(out, "Not waiting for running work: stopping now.")
				cut = true
			}
			if err := sleep(ctx, pollEvery); err != nil {
				return err
			}
		}
	}
	if !Healthy(ctx, base, wait) {
		return fmt.Errorf("capivaraflow did not answer at %s; see: sudo capi local logs", base)
	}
	fmt.Fprintf(out, "capivaraflow answers at %s\n", base)
	return nil
}

// show reads one property of the service from systemd.
func show(ctx context.Context, prop string) string {
	v, _ := systemctlOut(ctx, "show", "-p", prop, "--value", unit)
	return v
}

// HealthStatus is the status capivaraflow gives at base (ok, draining), or ""
// when it does not answer.
func HealthStatus(ctx context.Context, base string) string {
	c := &http.Client{Timeout: 2 * time.Second, Transport: insecureTransport()}
	req, err := http.NewRequestWithContext(ctx, "GET", base+"/api/v1/health", nil)
	if err != nil {
		return ""
	}
	res, err := c.Do(req)
	if err != nil {
		return ""
	}
	defer res.Body.Close()
	var h struct {
		Status string `json:"status"`
	}
	if json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&h) != nil {
		return ""
	}
	return h.Status
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
