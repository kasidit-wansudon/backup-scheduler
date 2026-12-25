package backup

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// open calls fn with the uncompressed content of a file made by compress.
func open(file string, fn func(io.Reader) error) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	zip, err := gzip.NewReader(bufio.NewReaderSize(f, 1<<16))
	if err != nil {
		return err
	}
	return fn(zip)
}

func (b *Backup) database(name string) (Database, error) {
	for _, d := range b.cfg.Databases {
		if d.Name == name {
			return d, nil
		}
	}
	return Database{}, fmt.Errorf("no database %q in the configuration", name)
}

// RestoreDatabase loads a backup into the database it came from or, with into,
// into another one. It does not touch a database that has tables unless overwrite
// is set. The account of the backup can only read, and the server may be the one
// that is lost: what is set in at replaces the host and the login.
func (b *Backup) RestoreDatabase(ctx context.Context, name, date, into string, overwrite bool, at Server) error {
	db, err := b.database(name)
	if err != nil {
		return err
	}
	if at.Host != "" {
		db.Host, db.Port = at.Host, at.Port
	}
	if at.User != "" {
		db.User, db.Password = at.User, at.Password
	}
	if problems := db.Server.check(); len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	if into == "" {
		into = db.Database
	}
	if !databaseName.MatchString(into) {
		return fmt.Errorf("%q is not a plain database name", into)
	}
	return b.fetched(ctx, name, date, func(o Object, file, dir string) error {
		login, err := db.login(dir)
		if err != nil {
			return err
		}
		tables, err := query(ctx, login, "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = '"+into+"'")
		if err != nil {
			return err
		}
		if tables != "0" && !overwrite {
			return fmt.Errorf("database %s on %s already has %s tables; restore into another one with --into, or replace them with --overwrite", into, db.Host, tables)
		}
		if err := createDatabase(ctx, login, into, file, true); err != nil {
			return err
		}
		if err := open(file, func(r io.Reader) error { return loadMySQL(ctx, login, into, r) }); err != nil {
			return fmt.Errorf("%s is only partly restored: %w", into, err)
		}
		b.log.Printf("%s: restored %s into database %s on %s", name, o.Key, into, db.Host)
		return nil
	})
}

// RestoreFiles extracts a backup into a new or empty directory.
func (b *Backup) RestoreFiles(ctx context.Context, name, date, into string) error {
	if !slices.ContainsFunc(b.cfg.Files, func(f Files) bool { return f.Name == name }) {
		return fmt.Errorf("no files %q in the configuration", name)
	}
	if into == "" {
		return errors.New("--into DIRECTORY is needed")
	}
	return b.fetched(ctx, name, date, func(o Object, file, _ string) error {
		return open(file, func(r io.Reader) error {
			n, err := unpackFiles(ctx, r, into)
			if err == nil {
				b.log.Printf("%s: restored %s, %d files in %s", name, o.Key, n, into)
			}
			return err
		})
	})
}

// fetched downloads a backup, verifies it completely and only then calls fn.
func (b *Backup) fetched(ctx context.Context, name, date string, fn func(o Object, file, dir string) error) error {
	catalog, err := b.Catalog(ctx)
	if err != nil {
		return err
	}
	o, err := catalog.Pick(name, date)
	if err != nil {
		return err
	}
	base, err := b.workDir()
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp(base, "restore-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "backup.gz")
	if err := fetch(ctx, b.store, o.Key, file); err != nil {
		return err
	}
	return fn(o, file, dir)
}

// URLer is a store that can hand out temporary download links.
type URLer interface {
	URL(ctx context.Context, key string, valid time.Duration) (string, error)
}

func (b *Backup) URL(ctx context.Context, name, date string, valid time.Duration) (string, error) {
	s, ok := b.store.(URLer)
	if !ok {
		return "", errors.New("only backups in S3 have a download link")
	}
	if valid < time.Second || valid > 7*24*time.Hour { // S3 would refuse the link only when somebody opens it
		return "", errors.New("a link can be valid for one second to seven days (168h)")
	}
	catalog, err := b.Catalog(ctx)
	if err != nil {
		return "", err
	}
	o, err := catalog.Pick(name, date)
	if err != nil {
		return "", err
	}
	return s.URL(ctx, o.Key, valid)
}

// Drill restores the newest backup of every source somewhere harmless and
// compares the result. only limits it to one source.
func (b *Backup) Drill(ctx context.Context, only string) error {
	err := b.locked(func(dir string) error {
		catalog, err := b.Catalog(ctx)
		if err != nil {
			return err
		}
		var errs []error
		found := false
		for _, src := range b.sources() {
			if only != "" && src.name != only {
				continue
			}
			found = true
			if err := b.drill(ctx, dir, src, catalog); err != nil {
				b.log.Printf("%s: DRILL FAILED: %v", src.name, err)
				errs = append(errs, fmt.Errorf("%s: %w", src.name, err))
			}
		}
		if !found {
			return fmt.Errorf("no source %q in the configuration", only)
		}
		return errors.Join(errs...)
	})
	b.notify("restore drill", err)
	return err
}

func (b *Backup) drill(ctx context.Context, base string, src source, catalog Catalog) error {
	o, err := catalog.Pick(src.name, "")
	if err != nil {
		return err
	}
	// A backup that restores perfectly and is three weeks old is a failure too.
	if c := b.cfg.cron; c != nil && c.Next(c.Next(o.At)).Before(b.now()) {
		return fmt.Errorf("the newest backup is from %s, at least one run since then has not stored anything", o.At.Format(time.DateTime))
	}
	dir, err := os.MkdirTemp(base, "drill-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "backup.gz")
	if err := fetch(ctx, b.store, o.Key, file); err != nil {
		return err
	}
	if src.ext == "tar.gz" {
		return open(file, func(r io.Reader) error {
			n, err := unpackFiles(ctx, r, filepath.Join(dir, "files"))
			if err == nil {
				b.log.Printf("%s: %s restores: %d files", src.name, o.Key, n)
			}
			return err
		})
	}
	return b.drillMySQL(ctx, dir, src.name, o, file)
}

// drillMySQL loads the dump into a scratch database, dumps that one again and
// compares the two dumps line by line.
func (b *Backup) drillMySQL(ctx context.Context, dir, name string, o Object, file string) (err error) {
	if b.cfg.Drill == nil {
		return errors.New("the configuration has no drill server to restore to")
	}
	login, err := b.cfg.Drill.login(dir)
	if err != nil {
		return err
	}
	if err := b.eventsAreSafe(ctx, login, file); err != nil {
		return err
	}
	scratch := "drill_" + strings.ReplaceAll(name, ".", "_")
	// It must be new: only what was created here is dropped below.
	if err := createDatabase(ctx, login, scratch, file, false); err != nil {
		return fmt.Errorf("%w (if an interrupted drill has left it, drop it by hand)", err)
	}
	defer func() {
		// also when ctx has ended: the scratch database is a copy of production
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_, dropErr := query(ctx, login, "DROP DATABASE `"+scratch+"`")
		err = errors.Join(err, dropErr)
	}()

	if err := open(file, func(r io.Reader) error { return loadMySQL(ctx, login, scratch, r) }); err != nil {
		return fmt.Errorf("restore: %w", err)
	}

	again := filepath.Join(dir, "again.gz")
	if _, _, err := compress(again, func(w io.Writer) error { return dumpMySQL(ctx, login, scratch, w) }); err != nil {
		return fmt.Errorf("dump the restored copy: %w", err)
	}
	var tables int
	if err := open(file, func(x io.Reader) error {
		return open(again, func(y io.Reader) error { tables, err = sameDump(x, y); return err })
	}); err != nil {
		return err
	}
	b.log.Printf("%s: %s restores: tables: %d, and a dump of the copy is identical", name, o.Key, tables)
	return nil
}

// eventsAreSafe stops a drill that would let copied events run, for example one
// that deletes old rows or sends something.
func (b *Backup) eventsAreSafe(ctx context.Context, login, file string) error {
	events := false
	if err := open(file, func(r io.Reader) error {
		return eachLine(bufio.NewReader(r), func(line []byte) error {
			events = events || bytes.HasPrefix(line, []byte("/*!50106 CREATE")) && bytes.Contains(line, []byte(" EVENT "))
			return nil
		})
	}); err != nil || !events {
		return err
	}
	on, err := query(ctx, login, "SELECT @@event_scheduler")
	if err != nil {
		return err
	}
	if on == "ON" {
		return errors.New("this backup contains events and the drill server would run them; start it with event_scheduler=OFF")
	}
	return nil
}

// sameDump compares two dumps without their comments and without the name of the
// database. It names the place of a difference, never the data.
func sameDump(x, y io.Reader) (tables int, err error) {
	a, b := bufio.NewReader(x), bufio.NewReader(y)
	place := "the beginning"
	for first := true; ; first = false {
		la, errA := dumpLine(a, &place, first)
		lb, errB := dumpLine(b, nil, first)
		if errA != nil && !errors.Is(errA, io.EOF) || errB != nil && !errors.Is(errB, io.EOF) {
			return tables, errors.Join(errA, errB)
		}
		if !bytes.Equal(la, lb) {
			return tables, fmt.Errorf("the restored copy differs from the backup after %q", place)
		}
		if errA != nil { // both are at the end, otherwise the lines had differed
			return tables, nil
		}
		if bytes.HasPrefix(la, []byte("CREATE TABLE ")) {
			tables++
		}
	}
}

// SHOW CREATE TABLE writes a column as "text COLLATE utf8mb4_unicode_ci" or, after
// a restore, as "text CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci". It is the
// same column: a collation belongs to one character set.
var impliedCharset = regexp.MustCompile("^(  `.*?) CHARACTER SET \\w+( COLLATE \\w+)")

func dumpLine(r *bufio.Reader, place *string, first bool) ([]byte, error) {
	for {
		line, err := r.ReadBytes('\n')
		if first || !bytes.HasPrefix(line, []byte("--")) {
			if bytes.HasPrefix(line, []byte("  `")) {
				line = impliedCharset.ReplaceAll(line, []byte("$1$2"))
			}
			return retarget(line, "x"), err
		}
		if place != nil && bytes.Contains(line, []byte(" for ")) {
			*place = strings.TrimSpace(strings.TrimPrefix(string(line), "--"))
		}
		if err != nil {
			return nil, err
		}
	}
}
