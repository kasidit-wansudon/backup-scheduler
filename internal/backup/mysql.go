package backup

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// login writes the credentials to an option file only we can read. On the
// command line everybody on the machine could see them with ps.
func (s Server) login(dir string) (file string, err error) {
	quote := func(v string) string {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(v) + `"`
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[client]\nhost=%s\nport=%d\nuser=%s\npassword=%s\n", quote(s.Host), s.Port, quote(s.User), quote(s.Password))
	if s.SSLMode != "" {
		fmt.Fprintf(&b, "ssl-mode=%s\n", quote(s.SSLMode))
	}
	f, err := os.CreateTemp(dir, "login-*.cnf") // mode 0600
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(b.String())
	return f.Name(), errors.Join(err, f.Close())
}

func tool(ctx context.Context, name, login string, args ...string) (*exec.Cmd, *bytes.Buffer) {
	// --defaults-file must come first. It also keeps ~/.my.cnf out.
	cmd := exec.CommandContext(ctx, name, append([]string{"--defaults-file=" + login}, args...)...)
	cmd.Env = append(os.Environ(), "MYSQL_TEST_LOGIN_FILE="+os.DevNull)
	stderr := new(bytes.Buffer)
	cmd.Stderr = stderr
	return cmd, stderr
}

func toolError(cmd *exec.Cmd, stderr *bytes.Buffer, err error) error {
	if err == nil {
		return nil
	}
	text := strings.TrimSpace(stderr.String())
	if len(text) > 2000 {
		text = "..." + text[len(text)-2000:]
	}
	return fmt.Errorf("%s: %w: %s", filepath.Base(cmd.Path), err, text)
}

// query runs one statement and returns the tab-separated result.
func query(ctx context.Context, login, sql string) (string, error) {
	cmd, stderr := tool(ctx, "mysql", login, "--default-character-set=utf8mb4", "--batch", "--raw", "--skip-column-names", "--execute="+sql)
	out, err := cmd.Output()
	return strings.TrimRight(string(out), "\n"), toolError(cmd, stderr, err)
}

// charsetLine starts every dump. mysqldump of a single database leaves the
// database's own character set out, and new tables would later get another one.
const charsetLine = "-- backup-scheduler: character set "

func dumpMySQL(ctx context.Context, login, database string, w io.Writer) error {
	charset, err := query(ctx, login, fmt.Sprintf("SELECT default_character_set_name, default_collation_name "+
		"FROM information_schema.schemata WHERE schema_name = '%s'", database))
	if err != nil {
		return err
	}
	name, collation, ok := strings.Cut(charset, "\t")
	if !ok {
		return fmt.Errorf("database %q does not exist or this user cannot see it", database)
	}
	grants, err := query(ctx, login, "SHOW GRANTS")
	if err != nil {
		return err
	}
	if missing := missingGrants(grants, database); len(missing) > 0 {
		return fmt.Errorf("mysqldump would leave things out without an error, this account needs: %s", strings.Join(missing, "; "))
	}
	if _, err := fmt.Fprintf(w, "%s%s %s\n", charsetLine, name, collation); err != nil {
		return err
	}

	cmd, stderr := tool(ctx, "mysqldump", login,
		"--single-transaction", "--quick", // one consistent snapshot, without locks and without loading tables into memory
		"--routines", "--triggers", "--events", // --triggers is the default, the other two are silently missing without the option
		"--hex-blob", "--default-character-set=utf8mb4",
		"--no-tablespaces",      // would need the PROCESS privilege
		"--set-gtid-purged=OFF", // the dump must load into any server
		"--skip-dump-date",      // two dumps of the same data are the same
		"--", database)
	out := &tail{Writer: w}
	cmd.Stdout = out
	if err := toolError(cmd, stderr, cmd.Run()); err != nil {
		return err
	}
	// The exit code alone is not enough: a dump cut off by a wrapper or a full
	// pipe can still end with 0. mysqldump writes this line last.
	if !bytes.Contains(out.last, []byte("-- Dump completed")) {
		return errors.New("mysqldump stopped before the end of the dump")
	}
	return nil
}

var grantLine = regexp.MustCompile("(?m)^GRANT (.+?) ON (?:(\\*)|[`\"](.+?)[`\"])\\.\\* TO ")

// missingGrants names the rights without which mysqldump does not see something
// and still ends with exit code 0. Where a missing right is an error (SHOW VIEW,
// EVENT), mysqldump says so itself.
func missingGrants(grants, database string) (missing []string) {
	has := func(wanted string, globalOnly bool) bool {
		for _, m := range grantLine.FindAllStringSubmatch(grants, -1) {
			rights, global, pattern := strings.ReplaceAll(m[1], ", ", ","), m[2] != "", m[3]
			if !global && (globalOnly || !likeMatch(pattern, database)) {
				continue
			}
			if list := strings.Split(rights, ","); slices.Contains(list, wanted) || slices.Contains(list, "ALL PRIVILEGES") {
				return true
			}
		}
		return false
	}
	if !has("SELECT", false) {
		missing = append(missing, "GRANT SELECT ON `"+database+"`.* (tables)")
	}
	if !has("TRIGGER", false) {
		missing = append(missing, "GRANT TRIGGER ON `"+database+"`.* (triggers)")
	}
	if !has("SHOW_ROUTINE", true) && !has("SELECT", true) {
		missing = append(missing, "GRANT SHOW_ROUTINE ON *.* (procedures and functions)")
	}
	return missing
}

// likeMatch is LIKE as GRANT uses it for database names: _ and % are wildcards
// and a backslash takes that away.
func likeMatch(pattern, name string) bool {
	var re strings.Builder
	re.WriteString("^")
	for i := 0; i < len(pattern); i++ {
		switch c := pattern[i]; {
		case c == '\\' && i+1 < len(pattern):
			i++
			re.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
		case c == '%':
			re.WriteString(".*")
		case c == '_':
			re.WriteString(".")
		default:
			re.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
		}
	}
	ok, _ := regexp.MatchString(re.String()+"$", name)
	return ok
}

type tail struct {
	io.Writer
	last []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.last = append(t.last, p[max(0, len(p)-64):]...)
	t.last = t.last[max(0, len(t.last)-64):]
	return t.Writer.Write(p)
}

// createDatabase makes the database a dump goes into, with the character set
// that is written in its first line.
func createDatabase(ctx context.Context, login, database, file string, mayExist bool) error {
	var first string
	if err := open(file, func(r io.Reader) (err error) {
		first, err = bufio.NewReader(r).ReadString('\n')
		return err
	}); err != nil {
		return err
	}
	rest, ok := strings.CutPrefix(first, charsetLine)
	charset, collation, _ := strings.Cut(strings.TrimSpace(rest), " ")
	if !ok || !databaseName.MatchString(charset) || !databaseName.MatchString(collation) {
		return errors.New("this is not a dump made by backup-scheduler")
	}
	create := "CREATE DATABASE "
	if mayExist {
		create += "IF NOT EXISTS "
	}
	_, err := query(ctx, login, fmt.Sprintf("%s`%s` CHARACTER SET %s COLLATE %s", create, database, charset, collation))
	return err
}

// loadMySQL feeds a dump to mysql.
func loadMySQL(ctx context.Context, login, database string, dump io.Reader) error {
	// --binary-mode: no client commands such as "system" out of the data.
	cmd, stderr := tool(ctx, "mysql", login, "--binary-mode", "--default-character-set=utf8mb4", database)
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	readErr := eachLine(bufio.NewReader(dump), func(line []byte) error {
		_, err := in.Write(retarget(line, database))
		return err
	})
	if readErr != nil {
		cmd.Process.Kill() // half a statement must not be executed as if it were whole
	}
	in.Close()
	err = toolError(cmd, stderr, cmd.Wait())
	if readErr != nil && stderr.Len() == 0 {
		return readErr // the cause; that mysql was killed is the effect
	}
	// Also without a message, for example when the system has killed it for its
	// memory: the last statements were read by mysql, but not executed.
	return err
}

// Around routines, triggers and events mysqldump writes
//
//	ALTER DATABASE `shop` CHARACTER SET latin1 ...
//
// with the name of the database that was dumped. Loaded into a copy, that line
// changes the original.
var alterDatabase = regexp.MustCompile("^ALTER DATABASE `(?:[^`]|``)*` (CHARACTER SET \\w+ COLLATE \\w+ ;;?\\s*)$")

func retarget(line []byte, database string) []byte {
	if len(line) > 1000 || !bytes.HasPrefix(line, []byte("ALTER DATABASE ")) {
		return line
	}
	return alterDatabase.ReplaceAll(line, []byte("ALTER DATABASE `"+strings.ReplaceAll(database, "$", "$$")+"` ${1}"))
}

// eachLine is a Scanner without a limit: one INSERT line can be megabytes long.
func eachLine(r *bufio.Reader, do func([]byte) error) error {
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			if err := do(line); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
