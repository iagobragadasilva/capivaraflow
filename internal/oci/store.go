package oci

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// ErrNotFound means the image is not in the local store.
var ErrNotFound = errors.New("image not found")

// Image is an unpacked image ready to run.
type Image struct {
	ID      string      `json:"id"` // sha256 of the config
	Refs    []string    `json:"refs"`
	Config  ImageConfig `json:"config"`
	Size    int64       `json:"size"` // compressed layers as downloaded; built images: their files
	Created time.Time   `json:"created"`
	// Layers are the image's layers by diff ID, bottom first. Images stored
	// before layers were shared have none and a flattened rootfs instead.
	Layers []string `json:"layers,omitempty"`
	// Lowers are the directories overlayfs stacks, top first.
	Lowers []string `json:"-"`
	// LastUsed is when a container last used the image (Touch), else when
	// it was stored. The image collector removes the oldest first.
	LastUsed time.Time `json:"-"`
}

// Store keeps images under one directory:
//
//	layers/<diff id[:16]>/fs          one unpacked layer, shared by every image using it
//	layers/<diff id[:16]>/layer.json  its full diff ID and size
//	images/<id>/image.json            metadata and the image's layers
//	images/<id>/rootfs                older images: one flattened root filesystem
//	images/<id>/used                  empty; its time is when a container last used the image
//	refs.json                         name -> id
//	tmp/                              downloads in progress
type Store struct {
	root  string
	chown bool
	mu    sync.Mutex
	locks map[string]*sync.Mutex

	// Unpack writes a plain layer tar into an empty directory. The default
	// unpacks in this process; the container engine replaces it to unpack
	// inside its user namespace, where file owners can be kept. lowers are
	// the layers below it, top first (for hard links to their files).
	Unpack func(dir string, r io.Reader, lowers []string) error
	// RemoveTree deletes a directory (files of other container users need
	// the engine's namespace).
	RemoveTree func(dir string) error
}

// NewStore opens (creating) a store. chown restores file owners, which only
// root can do; rootless stores leave everything owned by the capi local user.
func NewStore(root string) (*Store, error) {
	for _, d := range []string{"images", "layers", "tmp"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			return nil, err
		}
	}
	// Leftovers of interrupted pulls.
	if entries, err := os.ReadDir(filepath.Join(root, "tmp")); err == nil {
		for _, e := range entries {
			_ = removeAll(filepath.Join(root, "tmp", e.Name()))
		}
	}
	s := &Store{root: root, chown: os.Geteuid() == 0, locks: map[string]*sync.Mutex{}}
	s.Unpack = func(dir string, r io.Reader, lowers []string) error {
		return ApplyDiff(dir, r, "", s.chown, lowers)
	}
	s.RemoveTree = removeAll
	return s, nil
}

// Progress reports pull steps to a node log.
type Progress func(format string, args ...any)

func (s *Store) refLock(key string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.locks[key]
	if !ok {
		l = &sync.Mutex{}
		s.locks[key] = l
	}
	return l
}

// Get finds a local image by name or id.
func (s *Store) Get(name string) (Image, error) {
	id := strings.TrimPrefix(name, "sha256:")
	if len(id) == 64 {
		if img, err := s.load(id); err == nil {
			return img, nil
		}
	}
	ref, err := ParseReference(name)
	if err != nil {
		return Image{}, err
	}
	refs, err := s.refs()
	if err != nil {
		return Image{}, err
	}
	if id, ok := refs[ref.String()]; ok {
		return s.load(id)
	}
	return Image{}, ErrNotFound
}

// Ensure returns the local image, pulling it when missing (or always). An
// image that is here but that auth.Scope has not shown it may use (another
// workspace pulled it with a login) is asked of the registry again with
// auth: the registry decides, and nothing is downloaded twice. One built by
// another workspace is refused (ErrNotYours).
func (s *Store) Ensure(ctx context.Context, name string, auth Auth, always bool, progress Progress) (Image, error) {
	if !always {
		if img, err := s.Get(name); err == nil {
			ok, local := s.allowed(name, auth.Scope)
			if ok {
				return img, nil
			}
			if local {
				return Image{}, fmt.Errorf("image %s: %w", name, ErrNotYours)
			}
		}
	}
	return s.Pull(ctx, name, auth, progress)
}

// Pull downloads an image and unpacks it. Layers are verified against their
// digests and discarded after unpacking; only the root filesystem is kept.
func (s *Store) Pull(ctx context.Context, name string, auth Auth, progress Progress) (Image, error) {
	if progress == nil {
		progress = func(string, ...any) {}
	}
	ref, err := ParseReference(name)
	if err != nil {
		return Image{}, err
	}
	l := s.refLock(ref.String())
	l.Lock()
	defer l.Unlock()
	// A name of an image built here is not replaced by a registry's.
	if a, err := s.accessOf(ref.String()); err != nil {
		return Image{}, err
	} else if a != nil && a.Local {
		if !a.allows(auth.Scope) {
			return Image{}, fmt.Errorf("image %s: %w", ref.Short(), ErrNotYours)
		}
		return Image{}, fmt.Errorf("image %s was built on this server; it is not pulled", ref.Short())
	}
	refs, err := s.refs()
	if err != nil {
		return Image{}, err
	}
	img, err := s.pull(ctx, ref, auth, progress)
	if err != nil {
		return Image{}, err
	}
	return img, s.pulled(ref.String(), auth, refs[ref.String()], img.ID)
}

func (s *Store) pull(ctx context.Context, ref Reference, auth Auth, progress Progress) (Image, error) {

	c := newClient(ref, auth)
	m, _, err := c.manifest(ctx)
	if err != nil {
		return Image{}, err
	}
	id := strings.TrimPrefix(m.Config.Digest, "sha256:")
	// Images stored flattened, before layers were shared, are stored again
	// in layers (builds and new containers need them).
	if img, err := s.load(id); err == nil && len(img.Layers) > 0 {
		return img, s.tag(ref, id)
	}
	cfgBody, err := c.blob(ctx, m.Config.Digest)
	if err != nil {
		return Image{}, err
	}
	cfgRaw, err := readVerified(cfgBody, m.Config.Digest, 1<<22)
	if err != nil {
		return Image{}, err
	}
	var total int64
	for _, l := range m.Layers {
		total += l.Size
	}
	progress("pulling %s: %d layers, %s", ref.Short(), len(m.Layers), humanSize(total))
	return s.unpack(ref, cfgRaw, m.Layers, func(i int, d Descriptor) (io.ReadCloser, error) {
		progress("layer %d/%d %s (%s)", i+1, len(m.Layers), d.Digest[7:19], humanSize(d.Size))
		return c.blob(ctx, d.Digest)
	})
}

// unpack stores an image: each layer it does not have yet is fetched by
// open, verified (compressed digest and diff ID) and unpacked on its own.
func (s *Store) unpack(ref Reference, cfgRaw []byte, layers []Descriptor, open func(int, Descriptor) (io.ReadCloser, error)) (Image, error) {
	var cfg ImageConfig
	if err := json.Unmarshal(cfgRaw, &cfg); err != nil {
		return Image{}, fmt.Errorf("bad image config: %w", err)
	}
	if cfg.OS != "" && cfg.OS != "linux" {
		return Image{}, fmt.Errorf("image %s is for %s, not linux", ref.Short(), cfg.OS)
	}
	// Configs list each layer's diff ID; hand-made ones may not, and then
	// it is computed from the layer itself.
	known := len(cfg.RootFS.DiffIDs) == len(layers)
	if !known && len(cfg.RootFS.DiffIDs) > 0 {
		return Image{}, fmt.Errorf("image %s: its config lists %d layers, its manifest %d", ref.Short(), len(cfg.RootFS.DiffIDs), len(layers))
	}
	sum := sha256.Sum256(cfgRaw)
	id := hex.EncodeToString(sum[:])
	var size int64
	var chain []string
	for i, d := range layers {
		want := ""
		if known {
			want = cfg.RootFS.DiffIDs[i]
		}
		diffID, n, err := s.ensureLayer(chain, want, d, func() (io.ReadCloser, error) { return open(i, d) })
		if err != nil {
			return Image{}, fmt.Errorf("layer %d of %s: %w", i+1, ref.Short(), err)
		}
		chain = append(chain, diffID)
		size += n
	}
	cfg.RootFS.Type, cfg.RootFS.DiffIDs = "layers", chain
	img := Image{ID: id, Config: cfg, Size: size, Created: time.Now().UTC(), Layers: chain}
	if err := s.writeImage(img); err != nil {
		return Image{}, err
	}
	if err := s.tag(ref, id); err != nil {
		return Image{}, err
	}
	return s.load(id)
}

// ensureLayer makes sure a layer is unpacked, fetching it only when
// missing. below are the diff IDs under it (bottom first); diffID is its
// own, or empty when unknown (then computed). It returns the diff ID and
// the bytes read.
func (s *Store) ensureLayer(below []string, diffID string, d Descriptor, open func() (io.ReadCloser, error)) (string, int64, error) {
	if diffID != "" {
		if !strings.HasPrefix(diffID, "sha256:") || len(diffID) != 71 {
			return "", 0, fmt.Errorf("bad diff id %q", diffID)
		}
		l := s.refLock("layer:" + diffID)
		l.Lock()
		defer l.Unlock()
		if s.HasLayer(diffID) {
			return diffID, 0, nil
		}
	}
	rc, err := open()
	if err != nil {
		return "", 0, err
	}
	defer rc.Close()
	vr := newVerifier(rc, d.Digest)
	plain, err := decompress(vr, d.MediaType)
	if err != nil {
		return "", 0, err
	}
	diff := newVerifier(plain, diffID)
	tmp, err := os.MkdirTemp(filepath.Join(s.root, "tmp"), "layer-")
	if err != nil {
		return "", 0, err
	}
	defer s.RemoveTree(tmp)
	fsDir := filepath.Join(tmp, "fs")
	if err := os.Mkdir(fsDir, 0o755); err != nil {
		return "", 0, err
	}
	lowers := s.lowersOf(below)
	if err := s.Unpack(fsDir, diff, lowers); err != nil {
		return "", 0, err
	}
	if err := diff.check(); err != nil {
		return "", 0, fmt.Errorf("diff id: %w", err)
	}
	if err := vr.check(); err != nil {
		return "", 0, err
	}
	if diffID == "" {
		diffID = "sha256:" + hex.EncodeToString(diff.h.Sum(nil))
		l := s.refLock("layer:" + diffID)
		l.Lock()
		defer l.Unlock()
		if s.HasLayer(diffID) {
			return diffID, vr.n, nil
		}
	}
	meta, _ := json.Marshal(layerMeta{DiffID: diffID, Size: diff.n, Created: time.Now().UTC()})
	if err := os.WriteFile(filepath.Join(tmp, "layer.json"), meta, 0o600); err != nil {
		return "", 0, err
	}
	if err := os.Rename(tmp, s.layerDir(diffID)); err != nil && !s.HasLayer(diffID) {
		return "", 0, err
	}
	return diffID, vr.n, nil
}

type layerMeta struct {
	DiffID  string    `json:"diffId"`
	Size    int64     `json:"size"` // unpacked tar bytes
	Created time.Time `json:"created"`
	// Built layers come from image builds: their ID is the build step's
	// cache key, not a digest of their content.
	Built bool `json:"built,omitempty"`
}

func (s *Store) layerDir(diffID string) string {
	return filepath.Join(s.root, "layers", strings.TrimPrefix(diffID, "sha256:")[:16])
}

// HasLayer reports whether a layer is unpacked.
func (s *Store) HasLayer(diffID string) bool {
	if len(diffID) != 71 {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(s.layerDir(diffID), "layer.json"))
	if err != nil {
		return false
	}
	var m layerMeta
	return json.Unmarshal(raw, &m) == nil && m.DiffID == diffID
}

// lowersOf returns the layer directories of chain for overlayfs, top first.
func (s *Store) lowersOf(chain []string) []string {
	out := make([]string, len(chain))
	for i, d := range chain {
		out[len(chain)-1-i] = filepath.Join(s.layerDir(d), "fs")
	}
	return out
}

func (s *Store) writeImage(img Image) error {
	dir := filepath.Join(s.root, "images", img.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	meta, _ := json.MarshalIndent(img, "", "  ")
	tmp := filepath.Join(dir, "image.json.tmp")
	if err := os.WriteFile(tmp, meta, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "image.json"))
}

// Import loads an image saved with "docker save" (or any OCI image layout in
// a tar). It lets air-gapped hosts run images without a registry.
func (s *Store) Import(tarPath, name string) (Image, error) {
	tmp, err := os.MkdirTemp(filepath.Join(s.root, "tmp"), "import-")
	if err != nil {
		return Image{}, err
	}
	defer removeAll(tmp)
	if err := extractPlain(tarPath, tmp); err != nil {
		return Image{}, err
	}
	read := func(p string) ([]byte, error) {
		full, err := secureJoin(tmp, p)
		if err != nil {
			return nil, err
		}
		return os.ReadFile(full)
	}
	blob := func(digest string) string { return "blobs/sha256/" + strings.TrimPrefix(digest, "sha256:") }

	var cfgRaw []byte
	var layers []Descriptor
	var paths []string
	var tags []string
	if raw, err := read("manifest.json"); err == nil { // docker save
		var dm []struct {
			Config   string
			RepoTags []string
			Layers   []string
		}
		if err := json.Unmarshal(raw, &dm); err != nil || len(dm) == 0 {
			return Image{}, fmt.Errorf("import: bad manifest.json")
		}
		if cfgRaw, err = read(dm[0].Config); err != nil {
			return Image{}, err
		}
		tags = dm[0].RepoTags
		for _, l := range dm[0].Layers {
			layers = append(layers, Descriptor{})
			paths = append(paths, l)
		}
	} else if raw, err := read("index.json"); err == nil { // OCI layout
		var idx Manifest
		if err := json.Unmarshal(raw, &idx); err != nil || len(idx.Manifests) == 0 {
			return Image{}, fmt.Errorf("import: bad index.json")
		}
		d := idx.Manifests[0]
		for depth := 0; depth < 3; depth++ {
			raw, err := read(blob(d.Digest))
			if err != nil {
				return Image{}, err
			}
			var m Manifest
			if err := json.Unmarshal(raw, &m); err != nil {
				return Image{}, err
			}
			if len(m.Manifests) == 0 {
				if cfgRaw, err = read(blob(m.Config.Digest)); err != nil {
					return Image{}, err
				}
				for _, l := range m.Layers {
					layers = append(layers, l)
					paths = append(paths, blob(l.Digest))
				}
				break
			}
			if d, err = pickPlatform(m.Manifests); err != nil {
				return Image{}, err
			}
		}
	} else {
		return Image{}, fmt.Errorf("import: not a docker save or OCI layout archive")
	}
	if cfgRaw == nil {
		return Image{}, fmt.Errorf("import: no image found")
	}
	if name == "" && len(tags) > 0 {
		name = tags[0]
	}
	if name == "" {
		return Image{}, fmt.Errorf("import: give the image a name")
	}
	ref, err := ParseReference(name)
	if err != nil {
		return Image{}, err
	}
	if err := s.built(ref.String(), ""); err != nil { // imported by the server's administrator: open to every workspace
		return Image{}, err
	}
	return s.unpack(ref, cfgRaw, layers, func(i int, d Descriptor) (io.ReadCloser, error) {
		full, err := secureJoin(tmp, paths[i])
		if err != nil {
			return nil, err
		}
		return os.Open(full)
	})
}

// List returns all local images.
func (s *Store) List() ([]Image, error) {
	entries, err := os.ReadDir(filepath.Join(s.root, "images"))
	if err != nil {
		return nil, err
	}
	var out []Image
	for _, e := range entries {
		if img, err := s.load(e.Name()); err == nil {
			out = append(out, img)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out, nil
}

// Remove deletes a name; the image itself goes when no name is left (or
// when removed by id). inUse reports images still used by containers.
func (s *Store) Remove(name string, inUse func(id string) bool) (bool, error) {
	img, err := s.Get(name)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	refs, err := s.refsLocked()
	if err != nil {
		return false, err
	}
	byID := len(strings.TrimPrefix(name, "sha256:")) == 64
	if !byID {
		r, _ := ParseReference(name)
		delete(refs, r.String())
	}
	left := 0
	for k, v := range refs {
		if v == img.ID {
			if byID {
				delete(refs, k)
			} else {
				left++
			}
		}
	}
	// An image a container uses keeps its names: refuse before changing them.
	if left == 0 && inUse != nil && inUse(img.ID) {
		return false, fmt.Errorf("image %s is used by a container", shortID(img.ID))
	}
	if err := s.writeRefs(refs); err != nil {
		return false, err
	}
	if err := s.forgetLocked(refs); err != nil {
		return false, err
	}
	if left > 0 {
		return false, nil
	}
	if err := s.RemoveTree(filepath.Join(s.root, "images", img.ID)); err != nil {
		return true, err
	}
	return true, s.pruneLayers()
}

// pruneLayers removes layers no image uses any more.
func (s *Store) pruneLayers() error {
	// Reads image.json directly: callers may hold s.mu, which load needs.
	used := map[string]bool{}
	dirs, err := os.ReadDir(filepath.Join(s.root, "images"))
	if err != nil {
		return err
	}
	for _, d := range dirs {
		raw, err := os.ReadFile(filepath.Join(s.root, "images", d.Name(), "image.json"))
		if err != nil {
			continue
		}
		var img Image
		if json.Unmarshal(raw, &img) == nil {
			for _, l := range img.Layers {
				used[filepath.Base(s.layerDir(l))] = true
			}
		}
	}
	entries, err := os.ReadDir(filepath.Join(s.root, "layers"))
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !used[e.Name()] {
			// A build may still be assembling an image from its new layers.
			if raw, err := os.ReadFile(filepath.Join(s.root, "layers", e.Name(), "layer.json")); err == nil {
				var m layerMeta
				if json.Unmarshal(raw, &m) == nil && m.Built && time.Since(m.Created) < time.Hour {
					continue
				}
			}
			if err := s.RemoveTree(filepath.Join(s.root, "layers", e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// Touch records that a container uses the image now. The time is the
// modification time of an empty file kept beside image.json, so no
// metadata is rewritten on every container start.
func (s *Store) Touch(id string) {
	if len(id) != 64 || strings.ContainsAny(id, "/.") {
		return
	}
	p := filepath.Join(s.root, "images", id, "used")
	now := time.Now()
	if err := os.Chtimes(p, now, now); errors.Is(err, fs.ErrNotExist) {
		if f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			f.Close()
		}
	}
}

// DiskUsage sums the unpacked images and layers.
func (s *Store) DiskUsage() int64 {
	var n int64
	for _, d := range []string{"images", "layers"} {
		_ = filepath.WalkDir(filepath.Join(s.root, d), func(_ string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				if fi, err := d.Info(); err == nil {
					n += fi.Size()
				}
			}
			return nil
		})
	}
	return n
}

func (s *Store) load(id string) (Image, error) {
	if len(id) != 64 || strings.ContainsAny(id, "/.") {
		return Image{}, ErrNotFound
	}
	dir := filepath.Join(s.root, "images", id)
	raw, err := os.ReadFile(filepath.Join(dir, "image.json"))
	if err != nil {
		return Image{}, ErrNotFound
	}
	var img Image
	if err := json.Unmarshal(raw, &img); err != nil {
		return Image{}, err
	}
	if fi, err := os.Stat(filepath.Join(dir, "used")); err == nil {
		img.LastUsed = fi.ModTime().UTC()
	} else if fi, err := os.Stat(filepath.Join(dir, "image.json")); err == nil {
		img.LastUsed = fi.ModTime().UTC()
	}
	if len(img.Layers) > 0 {
		img.Lowers = s.lowersOf(img.Layers)
	} else {
		img.Lowers = []string{filepath.Join(dir, "rootfs")}
	}
	refs, _ := s.refs()
	for k, v := range refs {
		if v == id {
			r, _ := ParseReference(k)
			img.Refs = append(img.Refs, r.Short())
		}
	}
	sort.Strings(img.Refs)
	return img, nil
}

func (s *Store) refs() (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refsLocked()
}

func (s *Store) refsLocked() (map[string]string, error) {
	raw, err := os.ReadFile(filepath.Join(s.root, "refs.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	return m, json.Unmarshal(raw, &m)
}

func (s *Store) writeRefs(m map[string]string) error {
	raw, _ := json.MarshalIndent(m, "", "  ")
	tmp := filepath.Join(s.root, "refs.json.tmp")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.root, "refs.json"))
}

func (s *Store) tag(ref Reference, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	refs, err := s.refsLocked()
	if err != nil {
		return err
	}
	refs[ref.String()] = id
	if ref.Digest == "" {
		return s.writeRefs(refs)
	}
	return s.writeRefs(refs)
}

// verifier hashes a blob while it is read.
type verifier struct {
	r      io.Reader
	h      hash.Hash
	digest string
	n      int64
}

func newVerifier(r io.Reader, digest string) *verifier {
	v := &verifier{h: sha256.New(), digest: digest}
	v.r = io.TeeReader(r, writerFunc(func(b []byte) (int, error) {
		v.n += int64(len(b))
		return v.h.Write(b)
	}))
	return v
}

func (v *verifier) Read(b []byte) (int, error) { return v.r.Read(b) }

func (v *verifier) check() error {
	_, _ = io.Copy(io.Discard, v.r)
	if v.digest == "" {
		return nil // docker save layers are addressed by path
	}
	if got := "sha256:" + hex.EncodeToString(v.h.Sum(nil)); got != v.digest {
		return fmt.Errorf("digest mismatch: got %s, want %s", got[:19], v.digest[:19])
	}
	return nil
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

func readVerified(rc io.ReadCloser, digest string, max int64) ([]byte, error) {
	defer rc.Close()
	v := newVerifier(io.LimitReader(rc, max), digest)
	b, err := io.ReadAll(v)
	if err != nil {
		return nil, err
	}
	return b, v.check()
}

// extractPlain unpacks an archive of regular files and directories. The
// archive is not compressed, so its files cannot add up to more than its own
// size: a header claiming more (a sparse file) is refused.
func extractPlain(tarPath, dst string) error {
	f, err := os.Open(tarPath)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	var total int64
	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := path.Clean("/" + hdr.Name)
		target := filepath.Join(dst, filepath.FromSlash(name))
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o700); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if total += max(hdr.Size, 0); total > fi.Size() {
				return fmt.Errorf("import: %w (%s)", ErrTooLarge, humanSize(fi.Size()))
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			_, err = io.Copy(out, tr)
			out.Close()
			if err != nil {
				return err
			}
		}
	}
}

// removeAll also clears directories a layer left without write permission.
func removeAll(p string) error {
	_ = filepath.WalkDir(p, func(q string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(q, 0o700)
		}
		return nil
	})
	return os.RemoveAll(p)
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// LowersOf returns the directories of a chain of layers (diff IDs, bottom
// first) for overlayfs, top first.
func (s *Store) LowersOf(chain []string) []string { return s.lowersOf(chain) }

// ScratchDir makes a temporary directory on the store's file system, so
// it can be renamed into a layer.
func (s *Store) ScratchDir(prefix string) (string, error) {
	return os.MkdirTemp(filepath.Join(s.root, "tmp"), prefix)
}

// AdoptLayer moves fsDir (a layer in overlay's format) into the store as
// layer diffID. An existing layer with that ID wins and fsDir is removed.
func (s *Store) AdoptLayer(diffID, fsDir string) error {
	if !strings.HasPrefix(diffID, "sha256:") || len(diffID) != 71 {
		return fmt.Errorf("bad layer id %q", diffID)
	}
	l := s.refLock("layer:" + diffID)
	l.Lock()
	defer l.Unlock()
	if s.HasLayer(diffID) {
		return s.RemoveTree(fsDir)
	}
	tmp, err := s.ScratchDir("adopt-")
	if err != nil {
		return err
	}
	if err := os.Rename(fsDir, filepath.Join(tmp, "fs")); err != nil {
		_ = s.RemoveTree(tmp)
		return err
	}
	meta, _ := json.Marshal(layerMeta{DiffID: diffID, Size: treeSize(filepath.Join(tmp, "fs")), Created: time.Now().UTC(), Built: true})
	if err := os.WriteFile(filepath.Join(tmp, "layer.json"), meta, 0o600); err != nil {
		_ = s.RemoveTree(tmp)
		return err
	}
	if err := os.Rename(tmp, s.layerDir(diffID)); err != nil {
		_ = s.RemoveTree(tmp)
		if !s.HasLayer(diffID) {
			return err
		}
	}
	return nil
}

// Commit records an image made of layers (bottom first) with cfg, named
// name when given; the name then belongs to scope (see access.go).
func (s *Store) Commit(name, scope string, cfg ImageConfig, layers []string) (Image, error) {
	cfg.OS, cfg.RootFS.Type, cfg.RootFS.DiffIDs = "linux", "layers", layers
	if cfg.Architecture == "" {
		cfg.Architecture = runtimeArch()
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return Image{}, err
	}
	sum := sha256.Sum256(raw)
	img := Image{ID: hex.EncodeToString(sum[:]), Config: cfg, Created: time.Now().UTC(), Layers: layers}
	for _, l := range layers {
		var m layerMeta
		if raw, err := os.ReadFile(filepath.Join(s.layerDir(l), "layer.json")); err == nil && json.Unmarshal(raw, &m) == nil {
			img.Size += m.Size
		}
	}
	if err := s.writeImage(img); err != nil {
		return Image{}, err
	}
	if name != "" {
		ref, err := ParseReference(name)
		if err != nil {
			return Image{}, err
		}
		if err := s.tag(ref, img.ID); err != nil {
			return Image{}, err
		}
		if err := s.built(ref.String(), scope); err != nil {
			return Image{}, err
		}
	}
	return s.load(img.ID)
}

func runtimeArch() string { return runtime.GOARCH }

// DiskSize is how much an image's layers take unpacked, the size shown for
// it (layers shared with other images count in each). Images stored before
// layers were shared report their download size.
func (s *Store) DiskSize(img Image) int64 {
	var n int64
	for _, l := range img.Layers {
		var m layerMeta
		raw, err := os.ReadFile(filepath.Join(s.layerDir(l), "layer.json"))
		if err != nil || json.Unmarshal(raw, &m) != nil || m.Size == 0 {
			return img.Size
		}
		n += m.Size
	}
	if n == 0 {
		return img.Size
	}
	return n
}

// treeSize adds up the sizes of the regular files under dir.
func treeSize(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}
