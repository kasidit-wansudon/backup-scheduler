package backup

import (
	"archive/tar"
	"bytes"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func write(t *testing.T, file, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, file string) string {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestArchiveRoundTrip(t *testing.T) {
	src, dst := t.TempDir(), filepath.Join(t.TempDir(), "restored")
	long := strings.Repeat("ยาว", 30) + ".txt" // longer than the 100 bytes of an old tar header
	write(t, filepath.Join(src, "a", long), "thai")
	write(t, filepath.Join(src, "script.sh"), "#!/bin/sh")
	write(t, filepath.Join(src, "locked", "secret"), "x")
	write(t, filepath.Join(src, "cache", "tmp"), "no")
	write(t, filepath.Join(src, "cache", "deep", "tmp"), "no")
	write(t, filepath.Join(src, "a", "debug.log"), "no")
	os.Symlink("../script.sh", filepath.Join(src, "a", "link"))
	os.Symlink("/nowhere", filepath.Join(src, "broken"))
	os.Chmod(filepath.Join(src, "script.sh"), 0o750)
	old := time.Date(2020, 2, 3, 4, 5, 6, 789000000, time.UTC)
	os.Chtimes(filepath.Join(src, "script.sh"), old, old)
	os.Chtimes(filepath.Join(src, "a"), old, old)
	os.Chmod(filepath.Join(src, "locked"), 0o555)
	t.Cleanup(func() { os.Chmod(filepath.Join(src, "locked"), 0o755); os.Chmod(filepath.Join(dst, "locked"), 0o755) })

	// through a link, as with /srv/app/current
	current := filepath.Join(t.TempDir(), "current")
	os.Symlink(src, current)
	var tarball bytes.Buffer
	if err := packFiles(t.Context(), Files{Path: current, Exclude: []string{"cache/*", "*.log"}}, &tarball, func(w string) { t.Error(w) }); err != nil {
		t.Fatal(err)
	}
	n, err := unpackFiles(t.Context(), &tarball, dst)
	if err != nil {
		t.Fatal(err)
	}
	if n != 5 {
		t.Errorf("%d files, want 5", n)
	}
	if got := read(t, filepath.Join(dst, "a", long)); got != "thai" {
		t.Errorf("long name: %q", got)
	}
	if got := read(t, filepath.Join(dst, "a", "link")); got != "#!/bin/sh" {
		t.Errorf("through the link: %q", got)
	}
	if to, _ := os.Readlink(filepath.Join(dst, "broken")); to != "/nowhere" {
		t.Errorf("broken link points to %q", to)
	}
	for name, mode := range map[string]fs.FileMode{"script.sh": 0o750, "locked": 0o555} {
		if info, err := os.Stat(filepath.Join(dst, name)); err != nil || info.Mode().Perm() != mode {
			t.Errorf("%s: %v %v", name, info, err)
		}
	}
	for _, name := range []string{"script.sh", "a"} {
		if info, _ := os.Stat(filepath.Join(dst, name)); !info.ModTime().Equal(old) {
			t.Errorf("%s: time %v", name, info.ModTime())
		}
	}
	if left, _ := os.ReadDir(filepath.Join(dst, "cache")); len(left) != 0 {
		t.Errorf("cache was not excluded: %v", left)
	}
	if _, err := os.Stat(filepath.Join(dst, "a", "debug.log")); err == nil {
		t.Error("*.log was not excluded")
	}
}

func TestUnreadableFileFailsTheBackup(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read everything")
	}
	src := t.TempDir()
	write(t, filepath.Join(src, "ok"), "x")
	write(t, filepath.Join(src, "private"), "x")
	os.Chmod(filepath.Join(src, "private"), 0)
	if err := packFiles(t.Context(), Files{Path: src}, io.Discard, func(string) {}); err == nil {
		t.Fatal("a file is missing in the backup and nobody would know")
	}
}

func TestEmptyDirectoryIsNotABackup(t *testing.T) {
	src := t.TempDir()
	os.Mkdir(filepath.Join(src, "uploads"), 0o755)
	if err := packFiles(t.Context(), Files{Path: src}, io.Discard, func(string) {}); err == nil {
		t.Fatal("an unmounted volume counts as a good backup")
	}
}

// changing calls change once, when the header of "big" arrives: its size is
// promised then and nothing of its content is read.
type changing struct {
	bytes.Buffer
	change func()
}

func (c *changing) Write(p []byte) (int, error) {
	if c.change != nil && bytes.HasPrefix(p, []byte("big\x00")) {
		c.change()
		c.change = nil
	}
	return c.Buffer.Write(p)
}

func TestFilesThatChangeWhileTheyAreRead(t *testing.T) {
	for name, change := range map[string]func(file string){
		"grows":   func(f string) { os.WriteFile(f, bytes.Repeat([]byte("b"), 500_000), 0o644) },
		"shrinks": func(f string) { os.Truncate(f, 10) },
	} {
		src, dst := t.TempDir(), t.TempDir()
		big, vanishing := filepath.Join(src, "big"), filepath.Join(src, "c-vanishing")
		write(t, big, strings.Repeat("a", 200_000))
		write(t, vanishing, "x")
		write(t, filepath.Join(src, "z-last"), "last")
		syscall.Mkfifo(filepath.Join(src, "pipe"), 0o644) // reading it would wait forever
		var notes []string
		out := &changing{change: func() { change(big); os.Remove(vanishing) }}
		if err := packFiles(t.Context(), Files{Path: src}, out, func(n string) { notes = append(notes, n) }); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := unpackFiles(t.Context(), &out.Buffer, dst); err != nil {
			t.Fatalf("%s: the archive is broken: %v", name, err)
		}
		if got := read(t, filepath.Join(dst, "z-last")); got != "last" {
			t.Errorf("%s: the file after it is %q", name, got)
		}
		if got := len(read(t, filepath.Join(dst, "big"))); got != 200_000 {
			t.Errorf("%s: big has %d bytes", name, got)
		}
		all := strings.Join(notes, "\n")
		if !strings.Contains(all, "c-vanishing disappeared") || !strings.Contains(all, "pipe") || strings.Contains(all, "shrank") != (name == "shrinks") {
			t.Errorf("%s: notes: %s", name, all)
		}
	}
}

func TestExtractStaysInItsDirectory(t *testing.T) {
	for name, entries := range map[string][]tar.Header{
		"dots":             {{Name: "../evil", Typeflag: tar.TypeReg}},
		"absolute":         {{Name: "/tmp/backup-scheduler-evil", Typeflag: tar.TypeReg}},
		"through a link":   {{Name: "out", Typeflag: tar.TypeSymlink, Linkname: ".."}, {Name: "out/evil", Typeflag: tar.TypeReg}},
		"over a link":      {{Name: "f", Typeflag: tar.TypeSymlink, Linkname: "../evil"}, {Name: "f", Typeflag: tar.TypeReg}},
		"device":           {{Name: "disk", Typeflag: tar.TypeBlock}},
		"attributes above": {{Name: "..", Typeflag: tar.TypeDir, Mode: 0o777}},
	} {
		parent := t.TempDir()
		os.Chmod(parent, 0o700)
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		for _, h := range entries {
			if err := tw.WriteHeader(&h); err != nil {
				t.Fatal(err)
			}
		}
		tw.Close()
		if _, err := unpackFiles(t.Context(), &b, filepath.Join(parent, "in")); err == nil {
			t.Errorf("%s: extracted", name)
		}
		if _, err := os.Lstat(filepath.Join(parent, "evil")); err == nil {
			t.Errorf("%s: wrote outside", name)
		}
		if info, _ := os.Stat(parent); info.Mode().Perm() != 0o700 {
			t.Errorf("%s: changed the mode of the parent", name)
		}
	}
	if _, err := os.Lstat("/tmp/backup-scheduler-evil"); err == nil {
		t.Error("wrote to an absolute path")
	}
}

func TestExtractNeedsAnEmptyDirectory(t *testing.T) {
	dst := t.TempDir()
	write(t, filepath.Join(dst, "mine"), "x")
	if _, err := unpackFiles(t.Context(), new(bytes.Buffer), dst); err == nil {
		t.Fatal("extracted over existing files")
	}
}
