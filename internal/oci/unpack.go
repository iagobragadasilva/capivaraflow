package oci

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
)

// Limits against hostile layers.
const (
	maxLayerFileSize = 16 << 30
	maxSymlinkDepth  = 40
)

// Names of the OCI layer format for deletions.
const (
	whPrefix = ".wh."         // .wh.<name> deletes <name> of the layers below
	whMeta   = ".wh..wh."     // reserved (AUFS metadata)
	whOpaque = ".wh..wh..opq" // hides everything the layers below have in its directory
)

// ApplyDiff unpacks a layer tar (optionally gzip) into its own empty
// directory in overlayfs' format: deletions become whiteouts and opaque
// directories are marked, so the layer can be stacked as a lowerdir.
// lowers are the layers below (top first); a hard link to one of their files
// gets a copy, since overlayfs cannot link across layers. chown restores
// owners (root, or root of the containers' user namespace). Paths and links
// never leave dir.
func ApplyDiff(dir string, r io.Reader, mediaType string, chown bool, lowers []string) error {
	return applyDiff(dir, r, mediaType, chown, lowers, 0)
}

// ErrTooLarge is returned when an archive unpacks to more than allowed.
var ErrTooLarge = errors.New("the archive unpacks to more than allowed")

// UnpackLimited unpacks a plain or gzip tar (a build context) into dir,
// refusing it once its files add up to more than max bytes: a small
// compressed upload cannot fill the disk.
func UnpackLimited(dir string, r io.Reader, max int64) error {
	return applyDiff(dir, r, "", false, nil, max)
}

func applyDiff(dir string, r io.Reader, mediaType string, chown bool, lowers []string, max int64) error {
	br, err := decompress(r, mediaType)
	if err != nil {
		return err
	}
	u := &unpacker{root: dir, chown: chown, lowers: lowers, skipped: map[string]bool{}, max: max}
	tr := tar.NewReader(br)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read layer: %w", err)
		}
		if err := u.entry(hdr, tr); err != nil {
			return err
		}
	}
	if err := u.finish(); err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, br)
	return nil
}

type unpacker struct {
	// max, when above 0, caps the sum of the files' sizes (total so far).
	max, total int64
	root       string
	chown      bool
	lowers     []string
	// Directories to mark opaque once every entry is in (an opaque marker
	// may come before or after the directory's own entries).
	opaque []string
	// Directories holding xattr whiteouts (see mkWhiteout).
	xwhiteouts map[string]bool
	dirs       []dirMeta
	// Special files left out (devices): hard links to them are left out too.
	skipped map[string]bool
}

type dirMeta struct {
	path string
	hdr  *tar.Header
}

func (u *unpacker) entry(hdr *tar.Header, body io.Reader) error {
	if u.max > 0 {
		// The size a header claims, sparse files included, counts in full.
		if u.total += max(hdr.Size, 0); u.total > u.max {
			return fmt.Errorf("%w (%s)", ErrTooLarge, humanSize(u.max))
		}
	}
	name := path.Clean("/" + hdr.Name)
	if name == "/" {
		return nil
	}
	dir, base := path.Split(name)
	if base == whOpaque {
		parent, ok, err := u.parent(dir, true)
		if err != nil || !ok {
			return err
		}
		u.opaque = append(u.opaque, parent)
		return nil
	}
	if strings.HasPrefix(base, whMeta) || strings.Contains(dir, "/"+whMeta) {
		return nil // AUFS metadata (.wh..wh.plnk, .wh..wh.aufs): not files of the image
	}
	if strings.HasPrefix(base, whPrefix) {
		gone := strings.TrimPrefix(base, whPrefix)
		if gone == "" || gone == "." || gone == ".." {
			return fmt.Errorf("invalid whiteout %q", hdr.Name)
		}
		return u.whiteout(dir, gone)
	}
	parent, ok, err := u.parent(dir, false)
	if err != nil || !ok {
		return err
	}
	// The last element itself is never followed: a symlink there is replaced.
	target := filepath.Join(parent, base)
	mode := fs.FileMode(hdr.Mode) & fs.ModePerm
	if hdr.Mode&0o4000 != 0 {
		mode |= fs.ModeSetuid
	}
	if hdr.Mode&0o2000 != 0 {
		mode |= fs.ModeSetgid
	}
	if hdr.Mode&0o1000 != 0 {
		mode |= fs.ModeSticky
	}
	if !u.chown {
		// Files stay owned by the capi local user: never make them set-ID.
		mode &^= fs.ModeSetuid | fs.ModeSetgid
	}
	switch hdr.Typeflag {
	case tar.TypeDir:
		fi, err := os.Lstat(target)
		if err == nil && !fi.IsDir() {
			// A directory where this layer deleted something: the deletion
			// still hides the lower one's content.
			if IsWhiteout(target, fi) {
				u.opaque = append(u.opaque, target)
			}
			if err := removeAll(target); err != nil {
				return err
			}
		}
		if err := os.Mkdir(target, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		u.dirs = append(u.dirs, dirMeta{target, hdr})
		return nil
	case tar.TypeReg, tar.TypeRegA:
		if hdr.Size > maxLayerFileSize {
			return fmt.Errorf("layer file %s is too large", name)
		}
		if err := removeAll(target); err != nil {
			return err
		}
		f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, io.LimitReader(body, hdr.Size)); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	case tar.TypeSymlink:
		// Stored as written (absolute targets are the container's paths);
		// everything that resolves links here does so inside the layer.
		if err := removeAll(target); err != nil {
			return err
		}
		if err := os.Symlink(hdr.Linkname, target); err != nil {
			return err
		}
		if u.chown {
			_ = os.Lchown(target, hdr.Uid, hdr.Gid)
		}
		_ = lutimes(target, hdr.ModTime)
		return nil
	case tar.TypeLink:
		done, err := u.link(hdr, name, target)
		if err != nil || done {
			return err
		}
	case tar.TypeFifo:
		if err := removeAll(target); err != nil {
			return err
		}
		if err := mkfifo(target, uint32(mode.Perm())); err != nil {
			u.skipped[name] = true
			return nil
		}
	case tar.TypeChar, tar.TypeBlock:
		// The runtime gives containers their /dev, and devices cannot be
		// made in a user namespace: like rootless Podman, leave them out.
		u.skipped[name] = true
		return nil
	default:
		return nil // global headers and unknown types carry no file
	}
	return u.meta(target, hdr, mode)
}

// meta sets a file's owner, mode, extended attributes and times, in that
// order: chown clears set-ID bits and file capabilities.
func (u *unpacker) meta(target string, hdr *tar.Header, mode fs.FileMode) error {
	if u.chown {
		_ = os.Lchown(target, hdr.Uid, hdr.Gid)
	}
	if err := os.Chmod(target, mode); err != nil {
		return err
	}
	setXattrs(target, hdr)
	_ = os.Chtimes(target, hdr.ModTime, hdr.ModTime)
	return nil
}

// link makes a hard link. Its target must be in the layer already (the
// spec's rule); a target in a lower layer gets a copy, since overlayfs keeps
// each layer on its own. done means nothing is left to set on the file.
func (u *unpacker) link(hdr *tar.Header, name, target string) (done bool, err error) {
	linked := path.Clean("/" + hdr.Linkname)
	if u.skipped[linked] {
		u.skipped[name] = true
		return true, nil
	}
	ldir, lbase := path.Split(linked)
	if lbase == "" {
		return false, fmt.Errorf("hard link %s: bad target %q", name, hdr.Linkname)
	}
	lparent, err := secureJoin(u.root, ldir)
	if err != nil {
		return false, err
	}
	// The link's own last element is not followed: links to symlinks link
	// the symlink.
	src := filepath.Join(lparent, lbase)
	if src == target {
		return true, nil
	}
	if fi, err := os.Lstat(src); err == nil && !fi.IsDir() && !IsWhiteout(src, fi) {
		if err := removeAll(target); err != nil {
			return false, err
		}
		if err := os.Link(src, target); err != nil {
			return false, fmt.Errorf("hard link %s: %w", name, err)
		}
		return true, nil
	}
	low, ok := lowerFile(u.lowers, linked)
	if !ok {
		return false, fmt.Errorf("hard link %s: %s is not in the layer or below it", name, linked)
	}
	if err := removeAll(target); err != nil {
		return false, err
	}
	if err := copyFile(low, target); err != nil {
		return false, fmt.Errorf("hard link %s: %w", name, err)
	}
	return false, nil
}

// whiteout records that gone, in directory dir of the layer, is deleted
// from the layers below. Per the spec it never deletes what this layer
// itself wrote: a file stays, a directory becomes opaque.
func (u *unpacker) whiteout(dir, gone string) error {
	parent, ok, err := u.parent(dir, true)
	if err != nil || !ok {
		return err // !ok: a parent is deleted already, and so is this
	}
	target := filepath.Join(parent, gone)
	fi, err := os.Lstat(target)
	switch {
	case err == nil && fi.IsDir():
		u.opaque = append(u.opaque, target)
		return nil
	case err == nil:
		return nil // already a whiteout, or a file of this layer
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	xattr, err := mkWhiteout(target)
	if err != nil {
		return fmt.Errorf("whiteout %s: %w", path.Join(dir, gone), err)
	}
	if xattr {
		if u.xwhiteouts == nil {
			u.xwhiteouts = map[string]bool{}
		}
		u.xwhiteouts[parent] = true
	}
	return nil
}

// parent resolves (inside the root) and creates the directory dir of the
// layer. A directory it has to make takes the mode, owner and times the
// layers below give it (overlayfs shows the top-most directory's). A
// whiteout on the way means this layer deleted that directory: for a
// deletion inside it there is nothing left to do (ok is false), and a new
// entry turns it into an opaque directory, which keeps the deletion.
func (u *unpacker) parent(dir string, deleting bool) (string, bool, error) {
	p, err := secureJoin(u.root, dir)
	if err != nil {
		return "", false, err
	}
	rel, err := filepath.Rel(u.root, p)
	if err != nil || rel == "." {
		return u.root, true, nil
	}
	cur := u.root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := u.mkdir(cur); err != nil {
				return "", false, err
			}
		case err != nil:
			return "", false, err
		case fi.IsDir():
		case IsWhiteout(cur, fi):
			if deleting {
				return "", false, nil
			}
			if err := removeAll(cur); err != nil {
				return "", false, err
			}
			if err := os.Mkdir(cur, 0o755); err != nil {
				return "", false, err
			}
			u.opaque = append(u.opaque, cur)
		default:
			// A file of this layer where a later entry wants a directory:
			// the later entry wins, as tar extraction does.
			if err := removeAll(cur); err != nil {
				return "", false, err
			}
			if err := u.mkdir(cur); err != nil {
				return "", false, err
			}
		}
	}
	return p, true, nil
}

// mkdir makes a directory the layer has no entry for, like the lower
// layers' one when they have it.
func (u *unpacker) mkdir(p string) error {
	if err := os.Mkdir(p, 0o755); err != nil {
		return err
	}
	rel, _ := filepath.Rel(u.root, p)
	if _, fi, ok := lowerEntry(u.lowers, filepath.ToSlash(rel)); ok && fi.IsDir() {
		hdr := &tar.Header{Mode: int64(fi.Mode().Perm()), ModTime: fi.ModTime()}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			hdr.Mode = int64(st.Mode & 0o7777)
			hdr.Uid, hdr.Gid = int(st.Uid), int(st.Gid)
		}
		u.dirs = append(u.dirs, dirMeta{p, hdr})
	}
	return nil
}

// isDir reports whether p, a directory made earlier in this layer, still is
// one at the same place: a later entry may have replaced it, or one of its
// parents, with a symlink, which must never be followed out of the layer.
func (u *unpacker) isDir(p string) bool {
	rel, err := filepath.Rel(u.root, p)
	if err != nil {
		return false
	}
	q, err := secureJoin(u.root, filepath.ToSlash(rel))
	if err != nil || q != p {
		return false
	}
	fi, err := os.Lstat(p)
	return err == nil && fi.IsDir()
}

func (u *unpacker) finish() error {
	opaque := map[string]bool{}
	for _, d := range u.opaque {
		if opaque[d] || !u.isDir(d) {
			continue
		}
		opaque[d] = true
		if err := markOpaque(d); err != nil {
			return fmt.Errorf("opaque %s: %w", strings.TrimPrefix(d, u.root), err)
		}
	}
	for d := range u.xwhiteouts {
		if !u.isDir(d) {
			continue
		}
		if opaque[d] {
			// The directory hides everything below anyway, and overlayfs
			// only reads xattr whiteouts in directories marked for them.
			entries, _ := os.ReadDir(d)
			for _, e := range entries {
				p := filepath.Join(d, e.Name())
				if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() && IsWhiteout(p, fi) {
					_ = os.Remove(p)
				}
			}
			continue
		}
		if err := markXWhiteouts(d); err != nil {
			return fmt.Errorf("whiteouts in %s: %w", strings.TrimPrefix(d, u.root), err)
		}
	}
	// The latest entry for a directory wins; setting a child's attributes
	// does not change its parent's time.
	done := map[string]bool{}
	for i := len(u.dirs) - 1; i >= 0; i-- {
		d := u.dirs[i]
		if done[d.path] {
			continue
		}
		done[d.path] = true
		if !u.isDir(d.path) {
			continue
		}
		mode := fs.FileMode(d.hdr.Mode) & fs.ModePerm
		if d.hdr.Mode&0o1000 != 0 {
			mode |= fs.ModeSticky
		}
		if u.chown {
			_ = os.Lchown(d.path, d.hdr.Uid, d.hdr.Gid)
			if d.hdr.Mode&0o2000 != 0 {
				mode |= fs.ModeSetgid
			}
		} else {
			// The capi local user owns the files: it must be able to read
			// the layer (hard links, builds) and remove it.
			mode |= 0o700
		}
		_ = os.Chmod(d.path, mode)
		setXattrs(d.path, d.hdr)
		_ = os.Chtimes(d.path, d.hdr.ModTime, d.hdr.ModTime)
	}
	return nil
}

// setXattrs restores the extended attributes a layer carries, where the
// kernel lets us; overlayfs' own attributes are never taken from a layer,
// and failures (no permission in a user namespace, no support) are ignored.
func setXattrs(p string, hdr *tar.Header) {
	for k, v := range hdr.PAXRecords {
		name, ok := strings.CutPrefix(k, "SCHILY.xattr.")
		if !ok || !xattrAllowed(name) {
			continue
		}
		_ = setxattr(p, name, []byte(v))
	}
}

func xattrAllowed(name string) bool {
	switch {
	case strings.HasPrefix(name, "user.overlay."):
		return false
	case strings.HasPrefix(name, "user."):
		return true
	}
	switch name {
	case "security.capability", "system.posix_acl_access", "system.posix_acl_default":
		return true
	}
	return false // trusted.* (overlayfs), security.selinux and others belong to the host
}

// lowerFile finds the regular file p in layers (top first), see lowerEntry.
func lowerFile(layers []string, p string) (string, bool) {
	q, fi, ok := lowerEntry(layers, p)
	return q, ok && fi.Mode().IsRegular()
}

// lowerEntry finds p in layers (top first) as overlayfs shows it: the
// top-most entry wins, a whiteout deletes, and an opaque directory hides
// the layers below it. Directories are not followed through symlinks (hard
// link targets and a layer's directories are real paths).
func lowerEntry(layers []string, p string) (string, fs.FileInfo, bool) {
	parts := strings.Split(strings.Trim(path.Clean("/"+p), "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		return "", nil, false
	}
	for _, l := range layers {
		cur := l
		stop := false
		for i, part := range parts {
			cur = filepath.Join(cur, part)
			fi, err := os.Lstat(cur)
			if err != nil {
				break // not in this layer
			}
			if IsWhiteout(cur, fi) {
				return "", nil, false
			}
			if i == len(parts)-1 {
				return cur, fi, true
			}
			if !fi.IsDir() {
				return "", nil, false
			}
			if IsOpaque(cur) {
				stop = true
			}
		}
		if stop {
			return "", nil, false
		}
	}
	return "", nil, false
}

func decompress(r io.Reader, mediaType string) (io.Reader, error) {
	switch {
	case strings.HasSuffix(mediaType, "zstd"):
		return nil, fmt.Errorf("zstd-compressed layers are not supported yet")
	case strings.HasSuffix(mediaType, "gzip"), mediaType == "":
		// Sniff: some registries label uncompressed layers as gzip and vice versa.
	}
	buf := newPeekReader(r)
	head, _ := buf.peek(2)
	if len(head) == 2 && head[0] == 0x1f && head[1] == 0x8b {
		return gzip.NewReader(buf)
	}
	return buf, nil
}

// secureJoin resolves p inside root, following symlinks as if root were "/",
// so a layer can never write outside its root filesystem.
func secureJoin(root, p string) (string, error) {
	parts := strings.Split(path.Clean("/"+p), "/")
	cur := ""
	links := 0
	for i := 0; i < len(parts); i++ {
		part := parts[i]
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			cur = path.Dir(cur)
			if cur == "." || cur == "/" {
				cur = ""
			}
			continue
		}
		next := cur + "/" + part
		fi, err := os.Lstat(filepath.Join(root, next))
		if err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			cur = next
			continue
		}
		links++
		if links > maxSymlinkDepth {
			return "", fmt.Errorf("too many symbolic links in %s", p)
		}
		target, err := os.Readlink(filepath.Join(root, next))
		if err != nil {
			return "", err
		}
		rest := parts[i+1:]
		if path.IsAbs(target) {
			cur = ""
		}
		parts = append(strings.Split(path.Clean(target), "/"), rest...)
		i = -1
	}
	return filepath.Join(root, filepath.FromSlash(cur)), nil
}

// peekReader lets decompress look at the first bytes.
type peekReader struct {
	r   io.Reader
	buf []byte
}

func newPeekReader(r io.Reader) *peekReader { return &peekReader{r: r} }

func (p *peekReader) peek(n int) ([]byte, error) {
	for len(p.buf) < n {
		b := make([]byte, n-len(p.buf))
		m, err := p.r.Read(b)
		p.buf = append(p.buf, b[:m]...)
		if err != nil {
			return p.buf, err
		}
	}
	return p.buf[:n], nil
}

func (p *peekReader) Read(b []byte) (int, error) {
	if len(p.buf) > 0 {
		n := copy(b, p.buf)
		p.buf = p.buf[n:]
		return n, nil
	}
	return p.r.Read(b)
}

// SecureJoin resolves p inside root without leaving it (see secureJoin).
func SecureJoin(root, p string) (string, error) { return secureJoin(root, p) }

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
