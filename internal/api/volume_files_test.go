package api

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"capivaraflow/internal/container"
	"capivaraflow/internal/domain"
)

// folderVolumes keeps volumes as folders, like the built-in engine.
type folderVolumes struct {
	container.Engine
	dir string
}

func (e folderVolumes) OpenVolumeRoot(name string, create bool) (*os.Root, error) {
	if name == "" || strings.ContainsAny(name, `/\`) || strings.HasPrefix(name, ".") {
		return nil, container.ErrNotFound
	}
	p := filepath.Join(e.dir, name)
	if create {
		if err := os.MkdirAll(p, 0o700); err != nil {
			return nil, err
		}
	} else if _, err := os.Stat(p); err != nil {
		return nil, container.ErrNotFound
	}
	return os.OpenRoot(p)
}

type noVolumeFiles struct{ container.Engine }

func doReq(t *testing.T, method, u, token string, body io.Reader) (int, string, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, u, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b), res.Header
}

func TestVolumeFilesAPI(t *testing.T) {
	f := ctlServer(t)
	ctx := context.Background()
	dir := t.TempDir()
	f.api.Infra.Engine = folderVolumes{dir: dir}
	f.api.Infra.VolumeUploadMax = 16
	if _, err := f.st.EnsureVolumes(ctx, f.ws, []string{"assets"}); err != nil {
		t.Fatal(err)
	}

	viewer := &domain.User{Email: "viewer@example.com", Name: "Viewer"}
	if err := f.st.CreateUser(ctx, viewer); err != nil {
		t.Fatal(err)
	}
	f.st.UpsertMember(ctx, f.ws, viewer.ID, domain.RoleViewer)
	asViewer := f.key(t, viewer.ID, "viewer")
	asAdmin := os.Getenv("CAPIVARAFLOW_TOKEN")
	base := f.server + "/api/v1/workspaces/" + f.ws + "/volumes/assets/files"
	q := func(p string) string { return "?path=" + url.QueryEscape(p) }

	// A viewer may not upload; an editor may.
	if code, _, _ := doReq(t, "PUT", base+"/content"+q("chars/hero.yaml"), asViewer, strings.NewReader("name: hero")); code != http.StatusForbidden {
		t.Fatalf("viewer upload: %d", code)
	}
	code, body, _ := doReq(t, "PUT", base+"/content"+q("chars/hero.yaml"), asAdmin, strings.NewReader("name: hero"))
	if code != http.StatusOK || !strings.Contains(body, `"size":10`) {
		t.Fatalf("upload: %d %s", code, body)
	}
	// A viewer lists and downloads.
	code, body, _ = doReq(t, "GET", base+q("chars"), asViewer, nil)
	if code != http.StatusOK || !strings.Contains(body, `"name":"hero.yaml"`) || !strings.Contains(body, `"dir":false`) {
		t.Fatalf("list: %d %s", code, body)
	}
	code, body, h := doReq(t, "GET", base+"/content"+q("chars/hero.yaml"), asViewer, nil)
	if code != http.StatusOK || body != "name: hero" || !strings.Contains(h.Get("Content-Disposition"), `attachment; filename=hero.yaml`) ||
		h.Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("download: %d %q %v", code, body, h)
	}
	// Paths stay in the volume.
	for _, p := range []string{"../x", "/etc/passwd", "a/../../x"} {
		if code, _, _ := doReq(t, "PUT", base+"/content"+q(p), asAdmin, strings.NewReader("x")); code != http.StatusBadRequest {
			t.Errorf("upload %q: %d", p, code)
		}
		if code, _, _ := doReq(t, "GET", base+"/content"+q(p), asAdmin, nil); code != http.StatusBadRequest {
			t.Errorf("download %q: %d", p, code)
		}
	}
	// The size limit.
	if code, _, _ := doReq(t, "PUT", base+"/content"+q("big.bin"), asAdmin, strings.NewReader(strings.Repeat("x", 17))); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("too large: %d", code)
	}
	// Deleting: viewers may not; a folder needs recursive.
	if code, _, _ := doReq(t, "DELETE", base+q("chars/hero.yaml"), asViewer, nil); code != http.StatusForbidden {
		t.Fatalf("viewer delete: %d", code)
	}
	if code, _, _ := doReq(t, "DELETE", base+q("chars"), asAdmin, nil); code != http.StatusBadRequest {
		t.Fatalf("folder without recursive: %d", code)
	}
	if code, _, _ := doReq(t, "DELETE", base+q("chars")+"&recursive=true", asAdmin, nil); code != http.StatusNoContent {
		t.Fatalf("recursive delete: %d", code)
	}
	if code, _, _ := doReq(t, "GET", base+"/content"+q("chars/hero.yaml"), asAdmin, nil); code != http.StatusNotFound {
		t.Fatalf("after delete: %d", code)
	}
	// Writes and deletes are audited.
	evs, err := f.st.ListAudit(ctx, domain.AuditQuery{WorkspaceID: f.ws, ActionPrefix: "infra.volume.file."})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, e := range evs {
		seen[e.Action] = true
	}
	if !seen["infra.volume.file.write"] || !seen["infra.volume.file.delete"] {
		t.Fatalf("audit: %+v", evs)
	}
	// Docker volumes are not reachable yet.
	f.api.Infra.Engine = noVolumeFiles{}
	if code, body, _ := doReq(t, "GET", base, asAdmin, nil); code != http.StatusNotImplemented || !strings.Contains(body, "Docker volumes") {
		t.Fatalf("docker: %d %s", code, body)
	}
}

// capi infra volume cp, files and remove do what the API does.
func TestVolumeFilesCLI(t *testing.T) {
	f := ctlServer(t)
	f.api.Infra.Engine = folderVolumes{dir: t.TempDir()}
	t.Setenv("CAPIVARAFLOW_WORKSPACE", f.ws)
	local := t.TempDir()
	os.MkdirAll(filepath.Join(local, "pack", "sfx"), 0o755)
	os.WriteFile(filepath.Join(local, "pack", "bg.png"), []byte("PNG"), 0o644)
	os.WriteFile(filepath.Join(local, "pack", "sfx", "boom.wav"), []byte("WAV"), 0o644)
	os.WriteFile(filepath.Join(local, "hero.yaml"), []byte("name: hero"), 0o644)

	capiFails(t, "not found", "volume", "cp", filepath.Join(local, "hero.yaml"), "assets:chars/hero.yaml")
	capiOK(t, "volume", "create", "assets")
	capiOK(t, "volume", "cp", filepath.Join(local, "hero.yaml"), "assets:chars/hero.yaml")
	capiOK(t, "volume", "cp", filepath.Join(local, "pack"), "assets:")
	if out := capiOK(t, "volume", "files", "assets"); !strings.Contains(out, "chars") || !strings.Contains(out, "pack") {
		t.Fatalf("files:\n%s", out)
	}
	if out := capiOK(t, "volume", "files", "assets", "--path", "pack/sfx"); !strings.Contains(out, "boom.wav") {
		t.Fatalf("files sfx:\n%s", out)
	}
	if out := capiOK(t, "volume", "read", "assets", "--path", "pack/sfx/boom.wav"); out != "WAV" {
		t.Fatalf("read: %q", out)
	}
	capiOK(t, "volume", "write", "assets", "--path", "notes.txt", "--content", "hello")
	// Download a folder into an existing one, and a file to a new name.
	back := t.TempDir()
	capiOK(t, "volume", "cp", "assets:pack", back)
	if b, _ := os.ReadFile(filepath.Join(back, "pack", "sfx", "boom.wav")); string(b) != "WAV" {
		t.Fatalf("downloaded %q", b)
	}
	capiOK(t, "volume", "cp", "assets:/chars/hero.yaml", filepath.Join(back, "h.yaml"))
	if b, _ := os.ReadFile(filepath.Join(back, "h.yaml")); string(b) != "name: hero" {
		t.Fatalf("downloaded %q", b)
	}
	capiFails(t, "", "volume", "cp", local, back)
	capiFails(t, "", "volume", "remove", "assets", "--path", "pack")
	capiOK(t, "volume", "remove", "assets", "--path", "pack", "--recursive")
	capiOK(t, "volume", "remove", "assets", "--path", "chars/hero.yaml")
	if out := capiOK(t, "volume", "files", "assets", "-o", "json"); !strings.Contains(out, `"chars"`) || strings.Contains(out, "pack") {
		t.Fatalf("after remove:\n%s", out)
	}
}
