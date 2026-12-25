package backup

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

type Backup struct {
	cfg   *Config
	store Store
	log   *log.Logger
}

func New(cfg *Config, store Store, log *log.Logger) *Backup {
	return &Backup{cfg: cfg, store: store, log: log}
}

func (b *Backup) now() time.Time { return time.Now().In(b.cfg.loc).Truncate(time.Second) }

// source is a database or a directory; write produces its content uncompressed.
type source struct {
	name, ext string
	write     func(ctx context.Context, dir string, w io.Writer, warn func(string)) error
}

func (b *Backup) sources() []source {
	var out []source
	for _, d := range b.cfg.Databases {
		out = append(out, source{d.Name, "sql.gz", func(ctx context.Context, dir string, w io.Writer, _ func(string)) error {
			login, err := d.login(dir)
			if err != nil {
				return err
			}
			return dumpMySQL(ctx, login, d.Database, w)
		}})
	}
	for _, f := range b.cfg.Files {
		out = append(out, source{f.Name, "tar.gz", func(ctx context.Context, _ string, w io.Writer, warn func(string)) error {
			return packFiles(ctx, f, w, warn)
		}})
	}
	return out
}

func (b *Backup) Catalog(ctx context.Context) (Catalog, error) {
	var c Catalog
	err := b.store.List(ctx, func(key string, size int64) {
		if o, ok := parseKey(key, size, b.cfg.loc); ok {
			c = append(c, o)
		}
	})
	if err != nil {
		return nil, fmt.Errorf("list the stored backups: %w", err)
	}
	return c, nil
}

// Run backs up every source. One that fails does not stop the others, and
// nothing old is deleted for a source whose new backup is not stored.
func (b *Backup) Run(ctx context.Context) error {
	err := b.locked(func(dir string) error {
		catalog, err := b.Catalog(ctx)
		if err != nil {
			return err
		}
		var errs []error
		for _, src := range b.sources() {
			if err := b.one(ctx, dir, src, catalog); err != nil {
				b.log.Printf("%s: FAILED: %v", src.name, err)
				errs = append(errs, fmt.Errorf("%s: %w", src.name, err))
			}
		}
		return errors.Join(errs...)
	})
	b.notify("backup", err)
	return err
}

func (b *Backup) one(ctx context.Context, dir string, src source, catalog Catalog) error {
	at := b.now()
	file := filepath.Join(dir, src.name+"."+src.ext)
	defer os.Remove(file)
	sum, size, err := compress(file, func(w io.Writer) error {
		return src.write(ctx, dir, w, func(warning string) { b.log.Printf("%s: note: %s", src.name, warning) })
	})
	if err != nil {
		return err
	}
	for _, tier := range b.cfg.Retention.due(catalog, src.name, at) {
		key := objectKey(tier, src.name, at, src.ext)
		if err := b.store.Put(ctx, key, file, sum); err != nil {
			return fmt.Errorf("store %s: %w", key, err)
		}
		b.log.Printf("%s: stored %s (%s, %s)", src.name, key, Bytes(size), time.Since(at).Round(time.Second))
		o, _ := parseKey(key, size, b.cfg.loc)
		catalog = append(catalog, o)
	}
	for _, old := range b.cfg.Retention.expired(catalog, src.name, at) {
		if err := b.store.Delete(ctx, old.Key); err != nil {
			return fmt.Errorf("the backup is stored, but the old %s could not be deleted: %w", old.Key, err)
		}
		b.log.Printf("%s: deleted %s", src.name, old.Key)
	}
	return nil
}

func compress(file string, write func(io.Writer) error) (sum string, size int64, err error) {
	f, err := os.OpenFile(file, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", 0, err
	}
	hash := sha256.New()
	buf := bufio.NewWriterSize(io.MultiWriter(f, hash), 1<<16)
	zip := gzip.NewWriter(buf)
	if err := write(zip); err != nil {
		f.Close()
		return "", 0, err
	}
	if err := errors.Join(zip.Close(), buf.Flush()); err != nil {
		f.Close()
		return "", 0, err
	}
	info, err := f.Stat()
	if err := errors.Join(err, f.Close()); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hash.Sum(nil)), info.Size(), nil
}

// Plan prints what Run would do now. It reads the store and changes nothing.
func (b *Backup) Plan(ctx context.Context, w io.Writer) error {
	catalog, err := b.Catalog(ctx)
	if err != nil {
		return err
	}
	at := b.now()
	for _, src := range b.sources() {
		after := catalog
		for _, tier := range b.cfg.Retention.due(catalog, src.name, at) {
			key := objectKey(tier, src.name, at, src.ext)
			fmt.Fprintln(w, "store ", key)
			o, _ := parseKey(key, 0, b.cfg.loc)
			after = append(slices.Clip(after), o)
		}
		for _, old := range b.cfg.Retention.expired(after, src.name, at) {
			fmt.Fprintln(w, "delete", old.Key)
		}
	}
	return nil
}

// Serve runs on the schedule until ctx ends. A run that was missed because the
// machine was off is made up for at the start: the stored backups tell when the
// last one was, so there is no state to lose.
func (b *Backup) Serve(ctx context.Context) error {
	if b.cfg.cron == nil {
		return errors.New("the configuration has no schedule")
	}
	next := b.firstRun(ctx)
	for {
		b.log.Printf("next backup at %s", next.Format(time.DateTime+" MST"))
		for b.now().Before(next) {
			// In small steps: a timer stands still while a laptop sleeps.
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(min(time.Until(next), 30*time.Second)):
			}
		}
		_ = b.Run(ctx) // logged and notified there; the next one still has to happen
		if ctx.Err() != nil {
			return nil
		}
		next = b.cfg.cron.Next(b.now())
	}
}

func (b *Backup) firstRun(ctx context.Context) time.Time {
	now := b.now()
	next := b.cfg.cron.Next(now)
	catalog, err := b.Catalog(ctx)
	if err != nil {
		b.log.Print(err)
		return next
	}
	for _, src := range b.sources() {
		last := catalog.Of(src.name)
		if len(last) == 0 || !b.cfg.cron.Next(last[0].At).After(now) {
			b.log.Printf("%s: a backup is overdue", src.name)
			return now
		}
	}
	return next
}

// locked gives fn a private directory and makes sure that no second backup or
// drill runs on this machine at the same time.
func (b *Backup) locked(fn func(dir string) error) error {
	base, err := b.workDir()
	if err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(base, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("another backup or drill is running")
	}
	// Whatever is left here belongs to a run that was killed, and it is a copy of
	// production data.
	dir := filepath.Join(base, "run")
	if err := errors.Join(os.RemoveAll(dir), os.Mkdir(dir, 0o700)); err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	return fn(dir)
}

// workDir is below tmp_dir, which may be the /tmp of everybody.
func (b *Backup) workDir() (string, error) {
	dir := filepath.Join(b.cfg.TmpDir, fmt.Sprintf("backup-scheduler-%d", os.Getuid()))
	if err := os.MkdirAll(b.cfg.TmpDir, 0o700); err != nil {
		return "", err
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || !info.IsDir() || int(st.Uid) != os.Getuid() || info.Mode().Perm() != 0o700 {
		return "", fmt.Errorf("%s was not created by this program, not using it", dir)
	}
	return dir, nil
}

func Bytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
