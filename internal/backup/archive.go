package backup

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// packFiles writes a tar of everything below src.Path. A file it is not allowed
// to read fails the backup; a file that disappeared or shrank while it ran is
// only reported, because on a live system that is normal.
func packFiles(ctx context.Context, src Files, w io.Writer, warn func(string)) error {
	// A path such as /srv/app/current is often a link, and walking a link finds nothing.
	root, err := filepath.EvalSymlinks(src.Path)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(w)
	files := 0
	err = filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, fs.ErrNotExist) && p != root {
			warn(p + " disappeared")
			return nil
		}
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if p == root && !e.IsDir() {
			rel = filepath.Base(root) // the source is a single file
		}
		rel = filepath.ToSlash(rel)
		if excluded(src.Exclude, rel) {
			if e.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		added, err := pack(tw, p, rel, warn)
		if added && !e.IsDir() {
			files++
		}
		return err
	})
	if err != nil {
		return err
	}
	if files == 0 {
		// More likely a volume that is not mounted than an intention.
		return fmt.Errorf("%s contains no files", src.Path)
	}
	return tw.Close()
}

// excluded matches a pattern with a slash against the whole path ("cache/*") and
// one without against the name ("*.log").
func excluded(patterns []string, rel string) bool {
	for _, p := range patterns {
		subject := rel
		if !strings.Contains(p, "/") {
			subject = path.Base(rel)
		}
		if ok, _ := path.Match(strings.TrimSuffix(p, "/"), subject); ok && rel != "." {
			return true
		}
	}
	return false
}

func pack(tw *tar.Writer, p, rel string, warn func(string)) (bool, error) {
	info, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		warn(p + " disappeared")
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var link string
	var body *os.File
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		if link, err = os.Readlink(p); err != nil {
			return false, err
		}
	case info.Mode().IsRegular():
		body, err = os.Open(p)
		if errors.Is(err, fs.ErrNotExist) {
			warn(p + " disappeared")
			return false, nil
		}
		if err != nil {
			return false, err
		}
		defer body.Close()
		if info, err = body.Stat(); err != nil { // the size of the file that is open now
			return false, err
		}
	case !info.IsDir():
		warn(p + " is a socket, pipe or device, skipped")
		return false, nil
	}
	h, err := tar.FileInfoHeader(info, link)
	if err != nil {
		return false, err
	}
	h.Name, h.Format = rel, tar.FormatPAX // long names, times below a second
	if info.IsDir() {
		h.Name += "/"
	}
	if err := tw.WriteHeader(h); err != nil || body == nil {
		return true, err
	}
	// The header has promised a size. A log that grew is cut there; one that
	// shrank is filled up, otherwise the rest of the archive would be unreadable.
	n, err := io.Copy(tw, io.LimitReader(body, h.Size))
	if err == nil && n < h.Size {
		warn(fmt.Sprintf("%s shrank while it was read, the end is filled with zeros", p))
		_, err = io.CopyN(tw, zeros{}, h.Size-n)
	}
	return true, err
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// unpackFiles extracts into dir, which must be new or empty. os.Root keeps every
// write inside it, also through a link that an earlier entry has created.
func unpackFiles(ctx context.Context, r io.Reader, dir string) (files int, err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, err
	}
	if old, err := os.ReadDir(dir); err != nil {
		return 0, err
	} else if len(old) > 0 {
		return 0, fmt.Errorf("%s is not empty", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, err
	}
	defer root.Close()

	var dirs []*tar.Header
	tr := tar.NewReader(contextReader{ctx, r})
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return files, err
		}
		if err := unpack(root, h, tr); err != nil {
			return files, fmt.Errorf("extract %s: %w", h.Name, err)
		}
		if h.Typeflag == tar.TypeDir {
			dirs = append(dirs, h)
		} else {
			files++
		}
	}
	// Last and from the inside out: a read-only directory could not be filled, and
	// every file changes the time of the directory it lands in.
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := attributes(root, dirs[i]); err != nil {
			return files, err
		}
	}
	return files, nil
}

func unpack(root *os.Root, h *tar.Header, body io.Reader) error {
	if parent := path.Dir(path.Clean(h.Name)); parent != "." {
		if err := root.MkdirAll(parent, 0o700); err != nil {
			return err
		}
	}
	switch h.Typeflag {
	case tar.TypeDir:
		return root.MkdirAll(path.Clean(h.Name), 0o700)
	case tar.TypeSymlink:
		if err := root.Symlink(h.Linkname, h.Name); err != nil {
			return err
		}
		return owner(root, h)
	case tar.TypeReg:
		f, err := root.OpenFile(h.Name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, body)
		return errors.Join(err, f.Close(), attributes(root, h))
	}
	return fmt.Errorf("unexpected entry of type %q", h.Typeflag)
}

func attributes(root *os.Root, h *tar.Header) error {
	name := path.Clean(h.Name)
	// chown first: it takes the setuid bit away
	return errors.Join(owner(root, h), root.Chmod(name, h.FileInfo().Mode()&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky)),
		root.Chtimes(name, time.Time{}, h.ModTime))
}

func owner(root *os.Root, h *tar.Header) error {
	if os.Geteuid() != 0 {
		return nil
	}
	return root.Lchown(path.Clean(h.Name), h.Uid, h.Gid)
}
