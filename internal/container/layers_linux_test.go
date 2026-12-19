package container

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"capivaraflow/internal/build"
	"capivaraflow/internal/oci"
)

// importLayers stores an image of plain layer tars (bottom first) under
// name, through a "docker save" archive.
func importLayers(t *testing.T, n *Native, name string, layers ...[]byte) {
	t.Helper()
	files := map[string][]byte{}
	var ids, paths []string
	for i, l := range layers {
		sum := sha256.Sum256(l)
		ids = append(ids, "sha256:"+hex.EncodeToString(sum[:]))
		p := "l" + strconv.Itoa(i) + "/layer.tar"
		files[p], paths = l, append(paths, p)
	}
	cfg, _ := json.Marshal(map[string]any{"os": "linux", "architecture": "amd64",
		"config": map[string]any{"Cmd": []string{"/bin/app", "echo", "x"}}, "rootfs": map[string]any{"type": "layers", "diff_ids": ids}})
	files["config.json"] = cfg
	files["manifest.json"], _ = json.Marshal([]map[string]any{{"Config": "config.json", "RepoTags": []string{name}, "Layers": paths}})
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for p, body := range files {
		tw.WriteHeader(&tar.Header{Name: p, Mode: 0o644, Size: int64(len(body))})
		tw.Write(body)
	}
	tw.Close()
	archive := filepath.Join(t.TempDir(), "img.tar")
	if err := os.WriteFile(archive, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := n.ImageStore().Import(archive, ""); err != nil {
		t.Fatal(err)
	}
}

func layerTar(hdrs ...*tar.Header) []byte {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, h := range hdrs {
		body := h.Linkname // regular files: the body travels in Linkname
		if h.Typeflag == tar.TypeReg {
			h.Size, h.Linkname = int64(len(body)), ""
		}
		tw.WriteHeader(h)
		if h.Typeflag == tar.TypeReg {
			tw.Write([]byte(body))
		}
	}
	tw.Close()
	return b.Bytes()
}

func kernelAtLeast(major, minor int) bool {
	var u unix.Utsname
	if unix.Uname(&u) != nil {
		return false
	}
	parts := strings.SplitN(unix.ByteSliceToString(u.Release[:]), ".", 3)
	if len(parts) < 2 {
		return false
	}
	ma, _ := strconv.Atoi(parts[0])
	mi, _ := strconv.Atoi(strings.TrimFunc(parts[1], func(r rune) bool { return r < '0' || r > '9' }))
	return ma > major || ma == major && mi >= minor
}

// Inside a container, layers stack the way their tars say: deletions,
// opaque directories, hard links to a lower layer's file, set-ID files and
// absolute symlinks hold, devices are left out; the attribute form of
// whiteouts hides too; and RUN steps that delete files give layers that keep
// them deleted when later steps and containers stack them.
func TestLayerEdgeCases(t *testing.T) {
	n := engine(t)
	ctx := context.Background()
	app, err := n.ImageStore().Get("test/app:1")
	if err != nil {
		t.Fatal(err)
	}
	appBytes, err := os.ReadFile(filepath.Join(app.Lowers[len(app.Lowers)-1], "bin/app"))
	if err != nil {
		t.Fatal(err)
	}
	dir := func(name string) *tar.Header { return &tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o755} }
	file := func(name, body string, mode int64) *tar.Header {
		return &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: mode, Linkname: body}
	}
	var base bytes.Buffer
	btw := tar.NewWriter(&base)
	for _, h := range []*tar.Header{dir("bin/"), dir("etc/"), dir("data/"), dir("opq/"), dir("xw/")} {
		btw.WriteHeader(h)
	}
	btw.WriteHeader(&tar.Header{Name: "bin/app", Mode: 0o755, Size: int64(len(appBytes))})
	btw.Write(appBytes)
	btw.Close()
	lower := layerTar(file("etc/passwd", "root:x:0:0::/root:/bin/sh\n", 0o644),
		file("data/gone", "gone", 0o644), file("data/keep", "keep", 0o644), file("data/tool", "tool", 0o755),
		file("opq/old", "old", 0o644), file("xw/a", "a", 0o644), file("xw/b", "b", 0o644))
	top := layerTar(dir("data/"), file("data/.wh.gone", "", 0o644),
		file("opq/.wh..wh..opq", "", 0o644), file("opq/new", "new", 0o644),
		&tar.Header{Name: "data/tool2", Typeflag: tar.TypeLink, Linkname: "data/tool"},
		file("data/su", "su", 0o4755),
		&tar.Header{Name: "abs", Typeflag: tar.TypeSymlink, Linkname: "/data/keep"},
		&tar.Header{Name: "data/dev", Typeflag: tar.TypeChar, Mode: 0o666, Devmajor: 1, Devminor: 3},
		dir("xw/"))
	importLayers(t, n, "test/layers:1", base.Bytes(), lower, top)
	img, err := n.ImageStore().Get("test/layers:1")
	if err != nil {
		t.Fatal(err)
	}
	// The attribute whiteout, by hand in the top layer (unpacking makes it
	// only where mknod is refused): overlayfs reads it since Linux 6.8.
	xattrForm := kernelAtLeast(6, 8)
	if xattrForm {
		xa := filepath.Join(img.Lowers[0], "xw", "a")
		if err := os.WriteFile(xa, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := unix.Setxattr(xa, "user.overlay.whiteout", []byte("y"), 0); err != nil {
			t.Fatal(err)
		}
		if err := unix.Setxattr(filepath.Dir(xa), "user.overlay.opaque", []byte("x"), 0); err != nil {
			t.Fatal(err)
		}
	}
	res, err := n.RunOnce(ctx, Spec{Image: "test/layers:1", Cmd: []string{"/bin/app", "cat",
		"/data/gone", "/data/keep", "/opq/old", "/opq/new", "/data/tool2", "/abs", "/xw/a", "/xw/b"}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/data/gone: missing", "/data/keep: keep", "/opq/old: missing", "/opq/new: new",
		"/data/tool2: tool", "/abs: keep", "/xw/b: b"}
	if xattrForm {
		want = append(want, "/xw/a: missing")
	}
	for _, w := range want {
		if !strings.Contains(res.Stdout, w+"\n") {
			t.Errorf("missing %q in:\n%s%s", w, res.Stdout, res.Stderr)
		}
	}
	res, _ = n.RunOnce(ctx, Spec{Image: "test/layers:1", Cmd: []string{"/bin/app", "ls", "/data/su", "/opq", "/data/dev", "/abs"}})
	suid := "-rwxr-xr-x" // the files' owner is the capi local user: no set-ID
	if n.ids.Multi() {
		suid = "urwxr-xr-x"
	}
	for _, w := range []string{"/data/su: " + suid, "/opq: drwxr-xr-x [new]", "/data/dev: missing", "/abs: Lrwxrwxrwx -> /data/keep"} {
		if !strings.Contains(res.Stdout, w+"\n") {
			t.Errorf("missing %q in:\n%s%s", w, res.Stdout, res.Stderr)
		}
	}

	// RUN steps, each on the layers before it: one deletes a file, one
	// replaces a directory with an empty one, one writes in it.
	plan, err := build.ParseDockerfile([]byte(`FROM test/layers:1
RUN ["/bin/app", "rm", "/data/keep"]
RUN ["/bin/app", "renew", "/opq"]
RUN ["/bin/app", "write", "/opq/again", "again"]
`))
	if err != nil {
		t.Fatal(err)
	}
	var logs []string
	built, err := n.Build(ctx, BuildRequest{Plan: plan, Tag: "test/layers-built:1", Log: func(l string) { logs = append(logs, l) }})
	if err != nil {
		t.Fatalf("build: %v\n%s", err, strings.Join(logs, "\n"))
	}
	res, err = n.RunOnce(ctx, Spec{Image: "test/layers-built:1", Cmd: []string{"/bin/app", "ls", "/data/keep", "/opq", "/abs"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"/data/keep: missing", "/opq: drwxr-xr-x [again]", "/abs: Lrwxrwxrwx -> /data/keep"} {
		if !strings.Contains(res.Stdout, w+"\n") {
			t.Errorf("missing %q in:\n%s%s", w, res.Stdout, res.Stderr)
		}
	}
	// The RUN layers hold overlayfs' own records: whiteouts for the
	// deletions, and the directory replaced is opaque (user.* form, as
	// the userxattr mount reads it).
	ls := built.Image.Lowers // top first: write, renew, rm, then the image's
	fi, err := os.Lstat(filepath.Join(ls[2], "data", "keep"))
	if err != nil || !oci.IsWhiteout(filepath.Join(ls[2], "data", "keep"), fi) {
		t.Fatalf("data/keep in the rm layer: %v %v, want a whiteout", fi, err)
	}
	if !oci.IsOpaque(filepath.Join(ls[1], "opq")) {
		t.Fatal("opq in the renew layer should be opaque")
	}
}

// The unpack helper (run inside the containers' namespace when they have a
// range of users) gets the layers below too, for hard links to their files.
func TestUnpackHelperLowers(t *testing.T) {
	low, dir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(low, "tool"), []byte("tool"), 0o755); err != nil {
		t.Fatal(err)
	}
	layer := bytes.NewReader(layerTar(&tar.Header{Name: "tool2", Typeflag: tar.TypeLink, Linkname: "tool", Mode: 0o755}))
	if err := unpackLayer(dir+"\n"+low, layer); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "tool2")); string(b) != "tool" {
		t.Fatalf("tool2 = %q", b)
	}
	if err := unpackLayer("relative\n"+low, bytes.NewReader(nil)); err == nil {
		t.Fatal("relative layer dir accepted")
	}
}
