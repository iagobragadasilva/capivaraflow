package container

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// PackVolume writes a named volume to w as a tar archive, names relative to
// the volume. It reads inside the containers' user namespace: files there
// belong to container users (a database's own user, mode 0700), which the
// capi local user outside cannot open. Owners in the archive are the
// container's.
func (n *Native) PackVolume(ctx context.Context, name string, w io.Writer) error {
	dir, err := n.VolumeDir(name)
	if err != nil {
		return err
	}
	if n.ids == nil {
		return packTree(dir, w)
	}
	return n.ids.helperIO(helperPack, dir, 0, 12*time.Hour, nil, w)
}

// packTree (helper mode, inside the namespace) archives the tree under root.
// Only folders, regular files and links are kept; what a running container
// removes or shrinks meanwhile does not break the archive.
func packTree(root string, w io.Writer) error {
	if !filepath.IsAbs(root) {
		return fmt.Errorf("not an absolute path: %s", root)
	}
	tw := tar.NewWriter(w)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if rel == "." {
			return nil
		}
		info, err := d.Info()
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		link := ""
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			if link, err = os.Readlink(p); err != nil {
				return nil
			}
		case info.IsDir(), info.Mode().IsRegular():
		default:
			return nil // sockets, devices, pipes
		}
		hdr, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		if info.IsDir() {
			hdr.Name += "/"
		}
		hdr.Uname, hdr.Gname = "", ""
		if !info.Mode().IsRegular() {
			return tw.WriteHeader(hdr)
		}
		f, err := os.Open(p)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		defer f.Close()
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		n, err := io.CopyN(tw, f, hdr.Size)
		if err == io.EOF {
			// The file shrank: pad so the archive stays valid.
			_, err = tw.Write(make([]byte, hdr.Size-n))
		}
		return err
	})
	if err != nil {
		return err
	}
	return tw.Close()
}
