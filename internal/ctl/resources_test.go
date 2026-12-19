package ctl

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"capivaraflow/internal/infra/resource"
)

// cliStdout runs fn and returns what it printed on standard output.
func cliStdout(t *testing.T, fn func()) string {
	t.Helper()
	rd, wr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = wr
	done := make(chan string)
	go func() { b, _ := io.ReadAll(rd); done <- string(b) }()
	fn()
	wr.Close()
	os.Stdout = old
	return <-done
}

func TestResourcesRemoteRef(t *testing.T) {
	for _, c := range []struct {
		in, name, path string
		ok             bool
	}{
		{"api:/app/x", "api", "/app/x", true},
		{"api:rel", "api", "rel", true},
		{"./local", "", "", false},
		{"dir/a:b", "", "", false},
		{`c\a:b`, "", "", false},
		{":x", "", "", false},
		{"api:", "", "", false},
	} {
		n, p, ok := remoteRef(c.in)
		if n != c.name || p != c.path || ok != c.ok {
			t.Errorf("remoteRef(%q) = %q %q %v", c.in, n, p, ok)
		}
	}
}

func TestResourcesIsResourceFile(t *testing.T) {
	for in, want := range map[string]bool{
		"kind: deployment\nname: api\n":                 true,
		"# c\n\n---\napiVersion: v1\nkind: \"Route\"\n": true,
		"kind: 'jobs'\n":                                true,
		"kind: workflow\n":                              false,
		"workflow: Report\nkind: job\n":                 false,
		"":                                              false,
		"# only a comment\n---\n":                       false,
		"apiVersion: v1\nkind: nothing-known\nname: thing\n": false,
	} {
		if got := isResourceFile([]byte(in)); got != want {
			t.Errorf("isResourceFile(%q) = %v", in, got)
		}
	}
}

func TestResourcesOutcomes(t *testing.T) {
	for _, c := range []struct {
		o    outcome
		want string
	}{
		{outcome{Kind: "route", Name: "a", Action: "created"}, "route/a created"},
		{outcome{Kind: "route", Name: "a", Action: "updated", DryRun: true}, "route/a would be updated"},
		{outcome{Kind: "route", Name: "a", Action: "unchanged", DryRun: true}, "route/a unchanged"},
	} {
		if got := c.o.line(); got != c.want {
			t.Errorf("line = %q, want %q", got, c.want)
		}
	}
	list := []outcome{
		{Kind: "deployment", Name: "api", Action: "updated", Changes: []resource.Change{{Field: "replicas", Before: 1, After: 3}}},
		{Kind: "volume", Name: "v", Action: "created", Changes: []resource.Change{{Field: "sizeMb", After: 1}}},
	}
	out := cliStdout(t, func() {
		if err := printOutcomes(list, ""); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(out, "deployment/api updated\n  ") || !strings.Contains(out, "replicas") || strings.Contains(out, "sizeMb") {
		t.Fatalf("outcomes:\n%s", out)
	}
	out = cliStdout(t, func() { _ = printOutcomes(list, "json") })
	if !strings.Contains(out, `"action": "updated"`) {
		t.Fatalf("json:\n%s", out)
	}
}

func TestResourcesPrintAction(t *testing.T) {
	for _, c := range []struct {
		action string
		out    any
		output string
		want   string
	}{
		{"exec", map[string]any{"output": "hi", "run": "r1"}, "", "hi\n"},
		{"exec", map[string]any{"output": "hi\n"}, "", "hi\n"},
		{"exec", map[string]any{"output": ""}, "", ""},
		{"restart", map[string]any{"message": "restarting"}, "", "restarting\n"},
		{"check", map[string]any{"url": "http://a/", "status": 200, "body": "ok", "note": "a note"}, "", "GET http://a/\na note\nHTTP 200\nok\n"},
		{"request", map[string]any{"status": 404, "body": "nope", "headers": map[string]any{}, "x": 1}, "", "HTTP 404\nnope\n"},
		{"read", map[string]any{"content": "file", "size": 4, "a": 1, "b": 2}, "", "file"},
		{"runs", []any{map[string]any{"id": "r1"}}, "", "- id: r1\n"},
		{"files", map[string]any{"content": "x", "a": 1, "b": 2, "c": 3}, "", "content: x"},
		{"runs", map[string]any{"message": "m"}, "json", `"message": "m"`},
		{"logs", []any{map[string]any{"at": "2026-12-19T04:21:41Z", "ip": "203.0.113.4", "method": "GET", "host": "a.localhost", "path": "/x",
			"status": 404.0, "bytes": 2048.0, "durationMs": 3.0, "service": "web"}}, "", "203.0.113.4 GET a.localhost/x 404 2.0KB 3ms → web\n"},
		{"logs", []any{}, "", "no requests\n"},
		{"usage", []any{}, "", "no requests in that time\n"},
		{"usage", []any{map[string]any{"route": "site", "requests": 5.0, "errors": 1.0, "clientErrors": 2.0, "bytes": 3.0 * (1 << 20), "avgMs": 4.0, "maxMs": 9.0, "last": "bad"}},
			"", "site   5         1    2    3.0MB  4ms  9ms  bad"},
		{"logs", []any{map[string]any{"line": "x"}}, "", "- line: x\n"},
		{"logs", []any{"x"}, "", "- x\n"},
	} {
		got := cliStdout(t, func() {
			if err := printAction(c.action, c.out, c.output); err != nil {
				t.Error(err)
			}
		})
		if !strings.Contains(got, c.want) || (c.want == "" && got != "") {
			t.Errorf("printAction(%s, %v) = %q, want %q", c.action, c.out, got, c.want)
		}
	}
}

func TestResourcesDescribe(t *testing.T) {
	o := resource.Object{Kind: "deployment", Name: "api", Spec: map[string]any{"image": "x:1"},
		Status: &resource.Status{State: "failed", Summary: "0/1 ready", Reason: "CrashLoop", Message: "it ends", Details: map[string]any{"restarts": 3}},
		Meta:   &resource.Meta{UpdatedAt: time.Now(), Owner: "deployment/x", ManagedBy: &resource.Managed{WorkflowName: "Deploy"}}}
	out := cliStdout(t, func() { describe(o) })
	for _, w := range []string{"deployment/api", "State:    failed, 0/1 ready", "Reason:   CrashLoop: it ends", `by the workflow "Deploy"`,
		"Owner:    deployment/x", "Changed:", "image: x:1", "restarts: 3"} {
		if !strings.Contains(out, w) {
			t.Fatalf("missing %q in:\n%s", w, out)
		}
	}
	out = cliStdout(t, func() { describe(resource.Object{Kind: "network", Name: "n", Spec: map[string]any{}}) })
	if !strings.Contains(out, "network/n") || strings.Contains(out, "State:") {
		t.Fatalf("bare:\n%s", out)
	}
}

func TestResourcesCreateExamples(t *testing.T) {
	for _, k := range resource.Kinds() {
		ex := createExample(k)
		if k.Create && !strings.Contains(ex, "capi infra "+k.Name+" create") {
			t.Errorf("%s: example %q", k.Name, ex)
		}
	}
	if createExample(resource.Kind{Name: "nothing"}) != "" {
		t.Fatal("an example for an unknown kind")
	}
	// Every kind's commands are built, and help works for them.
	for _, cmd := range KindCommands() {
		if cmd.Short == "" || len(cmd.Commands()) < 2 {
			t.Errorf("%s: %q %d", cmd.Name(), cmd.Short, len(cmd.Commands()))
		}
	}
}

// cliTar builds an archive from entries name -> content ("/" at the end of
// a name: a folder).
func cliTar(t *testing.T, entries ...string) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, e := range entries {
		name, body, _ := strings.Cut(e, "=")
		if strings.HasSuffix(name, "/") {
			tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o755})
			continue
		}
		if strings.HasPrefix(body, "->") {
			tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: body[2:]})
			continue
		}
		tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))})
		tw.Write([]byte(body))
	}
	tw.Close()
	return &b
}

func TestResourcesUntar(t *testing.T) {
	dir := t.TempDir()
	// Into a folder that exists: the entries go inside it.
	if err := untar(cliTar(t, "app/", "app/a.txt=A", "app/sub/b.txt=B", "app/link=->a.txt"), dir); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "app", "sub", "b.txt")); string(b) != "B" {
		t.Fatalf("into: %q", b)
	}
	if _, err := os.Lstat(filepath.Join(dir, "app", "link")); err == nil {
		t.Fatal("a link was written")
	}
	// A new name: the copied folder or file takes it.
	renamed := filepath.Join(dir, "renamed")
	if err := untar(cliTar(t, "app/", "app/a.txt=A"), renamed); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(renamed, "a.txt")); string(b) != "A" {
		t.Fatalf("renamed folder: %q", b)
	}
	file := filepath.Join(dir, "one.txt")
	if err := untar(cliTar(t, "x.txt=X"), file); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(file); string(b) != "X" {
		t.Fatalf("renamed file: %q", b)
	}
	// Unsafe paths are refused.
	for _, bad := range []string{"../x=1", "/etc/x=1", "a/../../x=1", "..=1"} {
		if err := untar(cliTar(t, bad), filepath.Join(dir, "safe")); err == nil || !strings.Contains(err.Error(), "unsafe path") {
			t.Errorf("%s: %v", bad, err)
		}
	}
	// A broken archive, and places that cannot be written.
	if err := untar(strings.NewReader(strings.Repeat("x", 1024)), dir); err == nil {
		t.Fatal("a broken archive was read")
	}
	blocker := filepath.Join(dir, "blocker")
	os.WriteFile(blocker, []byte("x"), 0o600)
	if err := untar(cliTar(t, "d/", "d/x/"), filepath.Join(blocker, "in")); err == nil {
		t.Fatal("a folder under a file")
	}
	if err := untar(cliTar(t, "d/sub/f=1"), filepath.Join(blocker, "in")); err == nil {
		t.Fatal("a file's folder under a file")
	}
	if err := untar(cliTar(t, "d/", "d/f=1"), filepath.Join(dir, "app")); err != nil {
		t.Fatal(err)
	}
	if err := untar(cliTar(t, "d=x", "d/f=1"), filepath.Join(dir, "fileasdir")); err == nil {
		t.Fatal("a file where a folder is")
	}
	if err := untar(cliTar(t, "d/", "d/x/", "d/x=1"), filepath.Join(dir, "dirasfile")); err == nil {
		t.Fatal("a file where a folder is")
	}
	// The body is shorter than the header says.
	var short bytes.Buffer
	tw := tar.NewWriter(&short)
	tw.WriteHeader(&tar.Header{Name: "f", Typeflag: tar.TypeReg, Mode: 0o644, Size: 10000})
	tw.Write([]byte("abc"))
	if err := untar(bytes.NewReader(short.Bytes()), filepath.Join(dir, "short")); err == nil {
		t.Fatal("a cut archive")
	}
}

func TestResourcesTarPath(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "pack")
	os.MkdirAll(filepath.Join(src, "sub"), 0o755)
	os.WriteFile(filepath.Join(src, "a.txt"), []byte("A"), 0o644)
	os.WriteFile(filepath.Join(src, "sub", "b.txt"), []byte("B"), 0o644)
	os.Symlink("a.txt", filepath.Join(src, "link"))
	var b bytes.Buffer
	if err := tarPath(src, &b); err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	tr := tar.NewReader(&b)
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		body, _ := io.ReadAll(tr)
		names[h.Name] = string(body) + h.Linkname
	}
	if names["pack/a.txt"] != "A" || names["pack/sub/b.txt"] != "B" || names["pack/link"] != "a.txt" {
		t.Fatalf("archive: %v", names)
	}
	// Round trip.
	out := t.TempDir()
	b.Reset()
	tarPath(src, &b)
	if err := untar(&b, out); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(out, "pack", "sub", "b.txt")); string(got) != "B" {
		t.Fatalf("round trip: %q", got)
	}
	// One file.
	b.Reset()
	if err := tarPath(filepath.Join(src, "a.txt"), &b); err != nil {
		t.Fatal(err)
	}
	if h, err := tar.NewReader(&b).Next(); err != nil || h.Name != "a.txt" {
		t.Fatalf("one file: %v %v", h, err)
	}
	if err := tarPath(filepath.Join(dir, "missing"), &b); err == nil {
		t.Fatal("a missing path")
	}
	// A file that cannot be read.
	if os.Getuid() != 0 {
		locked := filepath.Join(dir, "locked")
		os.MkdirAll(filepath.Join(locked, "inner"), 0o755)
		os.WriteFile(filepath.Join(locked, "secret"), []byte("x"), 0o000)
		if err := tarPath(filepath.Join(locked, "secret"), io.Discard); err == nil {
			t.Fatal("an unreadable file")
		}
		os.Chmod(filepath.Join(locked, "inner"), 0o000)
		defer os.Chmod(filepath.Join(locked, "inner"), 0o755)
		if err := tarPath(locked, io.Discard); err == nil {
			t.Fatal("an unreadable folder")
		}
	}
	// A writer that fails.
	if err := tarPath(src, cliFailWriter{}); err == nil {
		t.Fatal("a failing writer")
	}
}

type cliFailWriter struct{}

func (cliFailWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// tunnel carries a local connection over a WebSocket, and says why the
// server refused one.
func TestResourcesTunnel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "refused") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"error":{"message":"not allowed here"}}`)
			return
		}
		if strings.Contains(r.URL.Path, "plain") {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			typ, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if string(data) == "bye" {
				c.Close(websocket.StatusNormalClosure, "")
				return
			}
			c.Write(r.Context(), typ, append([]byte("echo "), data...))
		}
	}))
	defer srv.Close()
	c, err := NewClient(Settings{Server: srv.URL, Token: "tok", Workspace: "ws"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	local, remote := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- c.tunnel(ctx, "/echo", remote) }()
	local.Write([]byte("hi"))
	buf := make([]byte, 64)
	n, _ := local.Read(buf)
	if string(buf[:n]) != "echo hi" {
		t.Fatalf("tunnel: %q", buf[:n])
	}
	local.Write([]byte("bye"))
	if err := <-done; err != nil {
		t.Fatalf("closed tunnel: %v", err)
	}
	local.Close()

	// The local side goes away while an answer comes.
	local, remote = net.Pipe()
	go func() { done <- c.tunnel(ctx, "/echo", remote) }()
	local.Write([]byte("x"))
	local.Close()
	if err := <-done; err != nil {
		t.Fatalf("local side closed: %v", err)
	}

	_, remote = net.Pipe()
	if err := c.tunnel(ctx, "/refused", remote); err == nil || err.Error() != "not allowed here" {
		t.Fatalf("refused: %v", err)
	}
	if err := c.tunnel(ctx, "/plain", remote); err == nil {
		t.Fatal("a plain error")
	}
}
