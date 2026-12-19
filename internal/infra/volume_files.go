package infra

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"capivaraflow/internal/container"
	"capivaraflow/internal/domain"
)

// Files of a workspace's volumes, put in and taken out by people (the API,
// capi infra volume cp, the Infrastructure page) instead of only by the
// containers and workflow steps that mount them. Every path goes through an
// os.Root opened on the volume, so neither "..", an absolute path nor a link
// a container left there reaches anything outside it.

// DefaultVolumeUploadMax is the largest file one upload may write when the
// server sets no limit (containers.volume_upload_max_mb).
const DefaultVolumeUploadMax int64 = 512 << 20

// DefaultBuildContextMax caps an uploaded build context when the server sets
// no limit (containers.build_context_max_mb).
const DefaultBuildContextMax int64 = 1 << 30

// BuildContextLimit is the most an uploaded build context may weigh, sent
// and once unpacked.
func (m *Manager) BuildContextLimit() int64 {
	if m != nil && m.BuildContextMax > 0 {
		return m.BuildContextMax
	}
	return DefaultBuildContextMax
}

// ErrVolumeFilesUnsupported means the server's container engine keeps its
// volumes where capivaraflow cannot reach their files (Docker).
var ErrVolumeFilesUnsupported = errors.New("files in volumes are not supported for Docker volumes yet: they need capivaraflow's built-in container engine")

// ErrVolumeFileTooLarge means an upload went past the size limit.
var ErrVolumeFileTooLarge = errors.New("the file is larger than the upload limit")

// VolumeEntry is a file or folder in a volume.
type VolumeEntry struct {
	Name    string    `json:"name"`
	Dir     bool      `json:"dir"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"modTime"`
}

// VolumeUploadLimit is the largest file one upload may write.
func (m *Manager) VolumeUploadLimit() int64 {
	if m.VolumeUploadMax > 0 {
		return m.VolumeUploadMax
	}
	return DefaultVolumeUploadMax
}

// CleanVolumePath checks a path inside a volume and returns it relative to
// the volume's root ("." is the root itself, allowed only when root is
// true). Absolute paths and ".." are refused rather than resolved.
func CleanVolumePath(p string, root bool) (string, error) {
	p = strings.TrimSpace(p)
	if strings.ContainsRune(p, 0) {
		return "", domain.Invalid("path", "the path holds a NUL character")
	}
	if strings.HasPrefix(p, "/") {
		return "", domain.Invalid("path", "use a path relative to the volume, without a leading /")
	}
	if slices.Contains(strings.Split(p, "/"), "..") {
		return "", domain.Invalid("path", `".." is not allowed in a path`)
	}
	c := path.Clean(p)
	if p == "" {
		c = "."
	}
	if c == "." && !root {
		return "", domain.Invalid("path", "set the path of a file in the volume")
	}
	return c, nil
}

// volumeRoot opens a volume of the workspace (by name); a volume the
// workspace has not got is not found. create makes its folder when no
// container made it yet.
func (m *Manager) volumeRoot(ctx context.Context, ws, name string, create bool) (*os.Root, error) {
	if m.Engine == nil {
		return nil, fmt.Errorf("%w: containers are not available on this server", domain.ErrInvalid)
	}
	vr, ok := m.Engine.(container.VolumeRoots)
	if !ok {
		return nil, ErrVolumeFilesUnsupported
	}
	res, err := m.Store.InfraResource(ctx, ws, "volume", name)
	if err != nil {
		return nil, err
	}
	r, err := vr.OpenVolumeRoot(res.Ref, create)
	if errors.Is(err, container.ErrNotFound) {
		return nil, domain.ErrNotFound
	}
	if err != nil && create {
		return nil, domain.Invalid("volume", err.Error())
	}
	return r, err
}

// notFound turns a missing path into domain.ErrNotFound.
func notFound(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return domain.ErrNotFound
	}
	return err
}

// ListVolumeFiles lists a folder of a volume: folders first, then files,
// each by name. A volume the workspace owns but no container made yet is
// empty.
func (m *Manager) ListVolumeFiles(ctx context.Context, ws, volume, dir string) ([]VolumeEntry, error) {
	rel, err := CleanVolumePath(dir, true)
	if err != nil {
		return nil, err
	}
	root, err := m.volumeRoot(ctx, ws, volume, false)
	if errors.Is(err, domain.ErrNotFound) && rel == "." {
		if _, e := m.Store.InfraResource(ctx, ws, "volume", volume); e == nil {
			return []VolumeEntry{}, nil
		}
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.Open(rel)
	if err != nil {
		return nil, notFound(err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, domain.Invalid("path", rel+" is a file, not a folder")
	}
	des, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	out := make([]VolumeEntry, 0, len(des))
	for _, d := range des {
		e := VolumeEntry{Name: d.Name(), Dir: d.IsDir()}
		if info, err := d.Info(); err == nil {
			e.ModTime = info.ModTime().UTC()
			if !e.Dir {
				e.Size = info.Size()
			}
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// OpenVolumeFile opens a regular file of a volume for reading; the caller
// closes it.
func (m *Manager) OpenVolumeFile(ctx context.Context, ws, volume, p string) (*os.File, fs.FileInfo, error) {
	rel, err := CleanVolumePath(p, false)
	if err != nil {
		return nil, nil, err
	}
	root, err := m.volumeRoot(ctx, ws, volume, false)
	if err != nil {
		return nil, nil, err
	}
	defer root.Close() // an open file outlives its root
	// Look before opening: opening a FIFO (or a device) blocks until someone
	// writes to it. O_NONBLOCK covers a swap between the look and the open;
	// the Stat below refuses what is not a regular file anyway.
	if fi, err := root.Stat(rel); err != nil {
		return nil, nil, notFound(err)
	} else if !fi.Mode().IsRegular() {
		return nil, nil, domain.Invalid("path", rel+" is not a file")
	}
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, notFound(err)
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, nil, domain.Invalid("path", rel+" is not a file")
	}
	return f, fi, nil
}

// WriteVolumeFile saves body at a path of a volume, making the volume and
// the missing folders on the way. The file is written aside and renamed
// into place, so a failed or too large upload leaves the old one intact.
// It returns the bytes written.
func (m *Manager) WriteVolumeFile(ctx context.Context, ws, volume, p string, body io.Reader) (int64, error) {
	rel, err := CleanVolumePath(p, false)
	if err != nil {
		return 0, err
	}
	root, err := m.volumeRoot(ctx, ws, volume, true)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	if fi, err := root.Lstat(rel); err == nil && fi.IsDir() {
		return 0, domain.Invalid("path", rel+" is a folder")
	}
	if d := path.Dir(rel); d != "." {
		if err := root.MkdirAll(d, 0o755); err != nil {
			return 0, domain.Invalid("path", "cannot make the folder "+d+": "+err.Error())
		}
	}
	var suffix [6]byte
	_, _ = rand.Read(suffix[:])
	tmp := path.Join(path.Dir(rel), ".upload-"+hex.EncodeToString(suffix[:]))
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return 0, notFound(err)
	}
	limit := m.VolumeUploadLimit()
	n, err := io.Copy(f, io.LimitReader(body, limit+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > limit {
		err = ErrVolumeFileTooLarge
	}
	if err == nil {
		err = root.Rename(tmp, rel)
	}
	if err != nil {
		_ = root.Remove(tmp)
		return 0, err
	}
	return n, nil
}

// RemoveVolumePath deletes a file of a volume, or a folder and everything
// in it when recursive is set. The volume itself is deleted with
// DELETE /volumes/{vol}, not here.
func (m *Manager) RemoveVolumePath(ctx context.Context, ws, volume, p string, recursive bool) error {
	rel, err := CleanVolumePath(p, false)
	if err != nil {
		return err
	}
	root, err := m.volumeRoot(ctx, ws, volume, false)
	if err != nil {
		return err
	}
	defer root.Close()
	fi, err := root.Lstat(rel)
	if err != nil {
		return notFound(err)
	}
	if !fi.IsDir() {
		return root.Remove(rel)
	}
	if !recursive {
		return domain.Invalid("path", rel+" is a folder; delete it with recursive=true")
	}
	return root.RemoveAll(rel)
}
