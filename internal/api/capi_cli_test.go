package api

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"capivaraflow/internal/ctl"
)

// capiCLI runs `capi ARGS...` (the command tree people use) with stdin as
// standard input and returns what it printed on standard output and
// standard error.
func capiCLI(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	rd, wr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	erd, ewr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	ird, iwr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	go func() { io.WriteString(iwr, stdin); iwr.Close() }()
	oldOut, oldErr, oldIn := os.Stdout, os.Stderr, os.Stdin
	os.Stdout, os.Stderr, os.Stdin = wr, ewr, ird
	done := make(chan string, 2)
	go func() { b, _ := io.ReadAll(rd); done <- string(b) }()
	go func() { b, _ := io.ReadAll(erd); done <- string(b) }()
	root := &cobra.Command{Use: "capi", SilenceUsage: true}
	root.AddGroup(ctl.HelpGroups()...)
	root.AddCommand(ctl.Commands(nil)...)
	root.SetArgs(args)
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	runErr := root.ExecuteContext(context.Background())
	wr.Close()
	ewr.Close()
	os.Stdout, os.Stderr, os.Stdin = oldOut, oldErr, oldIn
	ird.Close()
	out := <-done + <-done
	return out, runErr
}

// capiOK runs capi and fails the test when it fails.
func capiOK(t *testing.T, args ...string) string {
	t.Helper()
	out, err := capiCLI(t, "", args...)
	if err != nil {
		t.Fatalf("capi %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// capiFails runs capi and fails the test unless it fails saying want.
func capiFails(t *testing.T, want string, args ...string) string {
	t.Helper()
	out, err := capiCLI(t, "", args...)
	if err == nil || !strings.Contains(err.Error()+out, want) {
		t.Fatalf("capi %s: want an error with %q, got %v\n%s", strings.Join(args, " "), want, err, out)
	}
	return out
}

// The older list command points infrastructure at its own commands, and
// explain covers every kind.
func TestOlderListAndExplainKinds(t *testing.T) {
	for kind, want := range map[string]string{"applications": "capi infra deployment list", "route": "capi infra route list", "jobs": "capi infra job list"} {
		root := &cobra.Command{Use: "capi", SilenceUsage: true, SilenceErrors: true}
		root.AddGroup(ctl.HelpGroups()...)
		root.AddCommand(ctl.Legacy(nil))
		root.SetArgs([]string{"ctl", "list", kind})
		root.SetOut(io.Discard)
		if err := root.Execute(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ctl list %s: %v, want %q", kind, err, want)
		}
	}
	if out := capiOK(t, "explain", "deployments"); !strings.Contains(out, "DEPLOYMENT (kind: deployment)") || strings.Contains(out, "kind: route") {
		t.Fatalf("explain deployments: %s", out)
	}
	if out := capiOK(t, "explain", "infrastructure"); !strings.Contains(out, "(kind: route)") {
		t.Fatalf("explain infrastructure: %s", out)
	}
}
