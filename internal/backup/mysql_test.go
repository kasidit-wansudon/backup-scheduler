package backup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
)

// The tests in this file need a MySQL server and an account that may do
// everything: BACKUP_TEST_MYSQL=root@127.0.0.1:3306, password in
// BACKUP_TEST_PASSWORD. They only touch databases called backup_test* and drill_*.
func testServer(t *testing.T) (Server, string) {
	t.Helper()
	address := os.Getenv("BACKUP_TEST_MYSQL")
	if address == "" {
		t.Skip("BACKUP_TEST_MYSQL is not set")
	}
	user, hostport, _ := strings.Cut(address, "@")
	host, port, _ := strings.Cut(hostport, ":")
	s := Server{Host: host, User: user, Password: os.Getenv("BACKUP_TEST_PASSWORD")}
	s.Port, _ = strconv.Atoi(port)
	s.check()
	login, err := s.login(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	clean := func() {
		for _, db := range []string{"backup_test", "backup_test_copy", "drill_shop"} {
			if _, err := query(context.Background(), login, "DROP DATABASE IF EXISTS "+db); err != nil {
				t.Fatal(err)
			}
		}
	}
	clean()
	t.Cleanup(clean)
	return s, login
}

func sql(t *testing.T, login, statement string) string {
	t.Helper()
	out, err := query(t.Context(), login, statement)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

const shop = `
CREATE DATABASE backup_test CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci; USE backup_test;
SET NAMES utf8mb4;
CREATE TABLE orders (id INT AUTO_INCREMENT PRIMARY KEY, note TEXT, photo BLOB, paid DATETIME(6), price DECIMAL(20,6), meta JSON);
INSERT INTO orders (note, photo, paid, price, meta) VALUES
  ('สวัสดี 🍜 it''s "ok" \\ back', x'00FF5C270A0D1A', '2026-04-11 02:00:00.123456', 12345678901234.567891, '{"a": [1, null]}'),
  ('line one\nALTER DATABASE ` + "`backup_test`" + ` CHARACTER SET latin1 COLLATE latin1_bin ;\nline three', '', NULL, -0.000001, NULL),
  (NULL, NULL, NULL, NULL, NULL);
DELETE FROM orders WHERE id = 3;
CREATE TABLE empty_one (id INT PRIMARY KEY);
CREATE TABLE every_kind (
  a VARCHAR(20) CHARACTER SET latin1, b CHAR(3) CHARACTER SET latin1 COLLATE latin1_bin NOT NULL DEFAULT 'x', c VARCHAR(9) COLLATE utf8mb4_bin,
  d ENUM('é','b') DEFAULT 'b', e SET('x','y'), f FLOAT, g DOUBLE, h BIT(9), i GEOMETRY, j TIMESTAMP NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  k INT GENERATED ALWAYS AS (LENGTH(a)) STORED, l INT GENERATED ALWAYS AS (LENGTH(c)) VIRTUAL, m BINARY(4), n YEAR, o INT INVISIBLE,
  p INT, q VARCHAR(10) COMMENT 'it''s; -- a comment', r BIGINT UNSIGNED DEFAULT 18446744073709551615, s TIME(3), t VARCHAR(20) DEFAULT (UUID_SHORT()),
  FULLTEXT KEY (c), KEY func ((UPPER(a))), KEY pre (q(3) DESC), CONSTRAINT positive CHECK (p > 0), FOREIGN KEY (p) REFERENCES orders (id) ON DELETE CASCADE
) DEFAULT CHARSET=utf8mb4 COMMENT='mixed';
INSERT INTO every_kind (a, b, c, d, e, f, g, h, i, j, m, n, o, p, q, s) VALUES
  ('caf\u00e9', 'y', 'Ü', 'é', 'x,y', 0.1, 1e300, b'101010101', ST_GeomFromText('POINT(1 2)'), '2026-01-01 00:00:00', x'00', 2026, 5, 1, '\t', '-838:59:59');
CREATE TABLE parted (id INT, day DATE) PARTITION BY RANGE (YEAR(day)) (PARTITION p0 VALUES LESS THAN (2026), PARTITION p1 VALUES LESS THAN MAXVALUE);
INSERT INTO parted VALUES (3, '2025-01-01'), (1, '2027-01-01'), (3, '2025-01-01');
CREATE FUNCTION twice(x INT) RETURNS INT DETERMINISTIC RETURN x * 2;
CREATE VIEW paid AS SELECT id, note FROM orders WHERE paid IS NOT NULL;
CREATE VIEW doubled AS SELECT twice(id) AS d FROM paid;
CREATE PROCEDURE p() SELECT 'ก' AS letter;
CREATE TRIGGER t BEFORE INSERT ON orders FOR EACH ROW SET NEW.note = UPPER(NEW.note);
ALTER DATABASE backup_test CHARACTER SET latin1 COLLATE latin1_bin;
`

func shopBackup(t *testing.T) (*Backup, string, *bytes.Buffer) {
	t.Helper()
	server, login := testServer(t)
	cmd, stderr := tool(t.Context(), "mysql", login, "--default-character-set=utf8mb4")
	cmd.Stdin = strings.NewReader(shop)
	if err := cmd.Run(); err != nil {
		t.Fatal(toolError(cmd, stderr, err))
	}
	cfg := &Config{
		Timezone: "UTC", TmpDir: t.TempDir(), Local: &LocalConfig{Dir: t.TempDir()}, Retention: Retention{Daily: 2},
		Databases: []Database{{Name: "shop", Server: server, Database: "backup_test"}}, Drill: &server,
	}
	if err := cfg.check(); err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	out := new(bytes.Buffer)
	b := New(cfg, store, log.New(out, "", 0))
	return b, login, out
}

const charsetOf = "SELECT default_collation_name FROM information_schema.schemata WHERE schema_name = "

func TestMySQLRestoreIntoACopyLeavesTheOriginalAlone(t *testing.T) {
	b, login, _ := shopBackup(t)
	if err := b.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The original changes after the backup. mysqldump has written its name into
	// the dump, in lines that would change it back.
	sql(t, login, "ALTER DATABASE backup_test CHARACTER SET utf8mb4 COLLATE utf8mb4_bin; DELETE FROM backup_test.orders WHERE id = 1")
	if err := b.RestoreDatabase(t.Context(), "shop", "", "backup_test_copy", false, Server{}); err != nil {
		t.Fatal(err)
	}
	if got := sql(t, login, charsetOf+"'backup_test'"); got != "utf8mb4_bin" {
		t.Errorf("restoring a copy changed the original to %s", got)
	}
	if got := sql(t, login, charsetOf+"'backup_test_copy'"); got != "latin1_bin" {
		t.Errorf("the copy has collation %s", got)
	}
	if got := sql(t, login, "SELECT COUNT(*) FROM backup_test.orders"); got != "1" {
		t.Errorf("the original has %s rows", got)
	}
	row := sql(t, login, "SELECT HEX(note), HEX(photo), paid, price, meta FROM backup_test_copy.orders WHERE id = 1")
	if want := "E0B8AAE0B8A7E0B8B1E0B8AAE0B894E0B8B520F09F8D9C206974277320226F6B22205C206261636B\t00FF5C270A0D1A\t2026-04-11 02:00:00.123456\t12345678901234.567891\t{\"a\": [1, null]}"; row != want {
		t.Errorf("row 1 is\n%s, want\n%s", row, want)
	}
	if got := sql(t, login, "SELECT note LIKE '%`backup_test`%' FROM backup_test_copy.orders WHERE id = 2"); got != "1" {
		t.Error("the text of a row was rewritten")
	}
	if got := sql(t, login, "INSERT INTO backup_test_copy.orders (note) VALUES ('new'); SELECT id, note FROM backup_test_copy.orders ORDER BY id DESC LIMIT 1; CALL backup_test_copy.p()"); got != "4\tNEW\nก" {
		t.Errorf("trigger, counter or procedure: %q", got)
	}
}

func TestMySQLRestoreDoesNotReplaceTablesUnasked(t *testing.T) {
	b, login, _ := shopBackup(t)
	if err := b.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	sql(t, login, "UPDATE backup_test.orders SET note = 'today' WHERE id = 1")
	if err := b.RestoreDatabase(t.Context(), "shop", "", "", false, Server{}); err == nil || !strings.Contains(err.Error(), "--overwrite") {
		t.Fatalf("no question asked: %v", err)
	}
	if got := sql(t, login, "SELECT note FROM backup_test.orders WHERE id = 1"); got != "today" {
		t.Fatalf("note is %q", got)
	}
	if err := b.RestoreDatabase(t.Context(), "shop", "", "", true, Server{}); err != nil {
		t.Fatal(err)
	}
	if got := sql(t, login, "SELECT note = 'today' FROM backup_test.orders WHERE id = 1"); got != "0" {
		t.Error("--overwrite did not overwrite")
	}
}

func TestMySQLRestoreWithAnotherLogin(t *testing.T) {
	b, login, _ := shopBackup(t)
	if err := b.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The server of the configuration is gone and its account could only read.
	admin := b.cfg.Databases[0].Server
	b.cfg.Databases[0].Server = Server{Host: "127.0.0.1", Port: 1, User: "reader", Password: "x"}
	if err := b.RestoreDatabase(t.Context(), "shop", "", "backup_test_copy", false, Server{}); err == nil {
		t.Fatal("restored to a server that is not there")
	}
	if err := b.RestoreDatabase(t.Context(), "shop", "", "backup_test_copy", false, admin); err != nil {
		t.Fatal(err)
	}
	if got := sql(t, login, "SELECT COUNT(*) FROM backup_test_copy.orders"); got != "2" {
		t.Errorf("%s rows", got)
	}
}

func TestMySQLDrill(t *testing.T) {
	b, login, out := shopBackup(t)
	if err := b.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := b.Drill(t.Context(), "shop"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "tables: 4, and a dump of the copy is identical") {
		t.Errorf("log: %s", out)
	}
	if got := sql(t, login, "SHOW DATABASES LIKE 'drill%'"); got != "" {
		t.Errorf("the copy of production stays on the server: %s", got)
	}
	if got := sql(t, login, charsetOf+"'backup_test'"); got != "latin1_bin" {
		t.Errorf("the drill changed the original to %s", got)
	}

	// A database that is already there is not ours to drop.
	sql(t, login, "CREATE DATABASE drill_shop; CREATE TABLE drill_shop.mine (id INT)")
	if err := b.Drill(t.Context(), "shop"); err == nil {
		t.Error("used an existing database")
	}
	if got := sql(t, login, "SHOW TABLES IN drill_shop"); got != "mine" {
		t.Errorf("dropped a database that was not created by the drill: %q", got)
	}
}

func TestMySQLDrillFindsWhatARestoreLoses(t *testing.T) {
	b, _, _ := shopBackup(t)
	if err := b.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	// A mysql that loads everything without an error and gets one thing wrong.
	real, err := exec.LookPath("mysql")
	if err != nil {
		t.Fatal(err)
	}
	for change, place := range map[string]string{
		"s/02:00:00.123456/02:00:00.123000/":                "Dumping data for table `orders`",
		"/^INSERT INTO `parted`/d":                          "Dumping data for table `parted`",
		"s/COLLATE utf8mb4_bin/COLLATE utf8mb4_general_ci/": "Table structure for table `every_kind`",
		"s/x \\* 2/x * 3/":                                  "Dumping routines for database 'backup_test'",
	} {
		fakeTool(t, "mysql", `case "$*" in *--binary-mode*) sed '`+change+`' | `+real+` "$@";; *) exec `+real+` "$@";; esac`)
		err := b.Drill(t.Context(), "")
		if err == nil || !strings.Contains(err.Error(), "differs from the backup after") || !strings.Contains(err.Error(), place) {
			t.Errorf("%s: %v", change, err)
		} else if strings.Contains(err.Error(), "🍜") {
			t.Error("the message contains data")
		}
	}
}

func TestMySQLDrillDoesNotRunEvents(t *testing.T) {
	b, login, _ := shopBackup(t)
	sql(t, login, "CREATE EVENT backup_test.clean ON SCHEDULE EVERY 1 DAY DO DELETE FROM backup_test.orders")
	if err := b.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	before := sql(t, login, "SELECT @@GLOBAL.event_scheduler")
	defer sql(t, login, "SET GLOBAL event_scheduler = "+before)
	sql(t, login, "SET GLOBAL event_scheduler = ON")
	if err := b.Drill(t.Context(), ""); err == nil || !strings.Contains(err.Error(), "event_scheduler") {
		t.Errorf("with the scheduler on: %v", err)
	}
	sql(t, login, "SET GLOBAL event_scheduler = OFF")
	if err := b.Drill(t.Context(), ""); err != nil {
		t.Errorf("with the scheduler off: %v", err)
	}
}

func TestMySQLStrangePassword(t *testing.T) {
	server, login := testServer(t)
	password := `a"b\c'd #e;=ก `
	cmd, stderr := tool(t.Context(), "mysql", login, "--default-character-set=utf8mb4")
	cmd.Stdin = strings.NewReader(`DROP USER IF EXISTS backup_test@'%'; CREATE USER backup_test@'%' IDENTIFIED BY '` +
		strings.NewReplacer(`\`, `\\`, `'`, `''`).Replace(password) + `'`)
	if err := cmd.Run(); err != nil {
		t.Fatal(toolError(cmd, stderr, err))
	}
	defer sql(t, login, "DROP USER backup_test@'%'")
	server.User, server.Password = "backup_test", password
	mine, err := server.login(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(mine); info.Mode().Perm() != 0o600 {
		t.Errorf("mode of the option file: %v", info.Mode())
	}
	if got := sql(t, mine, "SELECT 1"); got != "1" {
		t.Error(got)
	}
	if err := dumpMySQL(t.Context(), mine, "mysql_private", io.Discard); err == nil || !strings.Contains(err.Error(), "does not exist or this user cannot see it") {
		t.Errorf("dump without rights: %v", err)
	}
}

func TestMissingGrants(t *testing.T) {
	const all = "GRANT SELECT, SHOW VIEW, EVENT, TRIGGER ON `shop\\_eu`.* TO `b`@`%`\n"
	for grants, want := range map[string]string{
		"GRANT USAGE ON *.* TO `b`@`%`\nGRANT SHOW_ROUTINE ON *.* TO `b`@`%`\n" + all:                          "",
		"GRANT USAGE ON *.* TO `b`@`%`\n" + all:                                                                "SHOW_ROUTINE",
		"GRANT SHOW_ROUTINE ON *.* TO `b`@`%`\nGRANT SELECT, SHOW VIEW ON `shop%`.* TO `b`@`%`":                "TRIGGER",
		"GRANT SHOW_ROUTINE ON *.* TO `b`@`%`\nGRANT SELECT, TRIGGER ON `shop_eu`.`orders` TO `b`@`%`":         "SELECT TRIGGER",
		"GRANT SHOW_ROUTINE, TRIGGER ON *.* TO `b`@`%`\nGRANT SELECT ON `shop`.* TO `b`@`%`":                   "SELECT",
		"GRANT SHOW_ROUTINE ON *.* TO `b`@`%`\nGRANT SELECT, TRIGGER ON `sho__eu`.* TO `b`@`%`":                "",
		"GRANT SELECT, TRIGGER ON *.* TO `b`@`%`":                                                              "",
		"GRANT ALL PRIVILEGES ON *.* TO `b`@`%` WITH GRANT OPTION":                                             "",
		"GRANT ALL PRIVILEGES ON `shop_eu`.* TO `b`@`%`":                                                       "SHOW_ROUTINE",
		"GRANT SHOW_ROUTINE ON *.* TO `b`@`%`\nGRANT SELECT, TRIGGER ON `shop\\_e`.* TO `b`@`%`":               "SELECT TRIGGER",
		"GRANT SHOW_ROUTINE ON *.* TO `b`@`%`\nGRANT SELECT, CREATE TEMPORARY TABLES, TRIGGER ON `%`.* TO `b`": "",
	} {
		var got []string
		for _, m := range missingGrants(grants, "shop_eu") {
			got = append(got, strings.Fields(m)[1])
		}
		if s := strings.Join(got, " "); s != want {
			t.Errorf("%s\nmissing %q, want %q", grants, s, want)
		}
	}
}

func TestMySQLNothingIsLeftOutSilently(t *testing.T) {
	b, login, _ := shopBackup(t)
	const user = "backup_test_reader@'%'"
	sql(t, login, "DROP USER IF EXISTS "+user+"; CREATE USER "+user+" IDENTIFIED BY 'x'; "+
		"GRANT SELECT, SHOW VIEW, TRIGGER, EVENT ON backup_test.* TO "+user)
	defer sql(t, login, "DROP USER "+user)
	b.cfg.Databases[0].User, b.cfg.Databases[0].Password = "backup_test_reader", "x"
	if err := b.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "SHOW_ROUTINE") {
		t.Fatalf("the procedures are missing in the backup: %v", err)
	}
	if c := catalog(t, b); len(c) != 0 {
		t.Fatalf("stored %v", keys(c))
	}
	sql(t, login, "GRANT SHOW_ROUTINE ON *.* TO "+user) // exactly what the README lists
	if err := b.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := b.Drill(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
}

// fakeTool puts a shell script in front of the real program.
func fakeTool(t *testing.T, name, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if p, _ := exec.LookPath(name); filepath.Dir(p) != dir {
		t.Fatal(p)
	}
}

const mysqlAnswers = `case "$*" in *GRANTS*) echo 'GRANT ALL PRIVILEGES ON *.* TO me' ;; *) printf 'utf8mb4\tutf8mb4_bin\n' ;; esac`

func TestIncompleteDump(t *testing.T) {
	fakeTool(t, "mysql", mysqlAnswers)
	for name, script := range map[string]string{
		"exit code":     "echo 'CREATE TABLE a (id int);'; echo '-- Dump completed'; echo 'Lost connection' >&2; exit 3",
		"silent ending": "echo 'CREATE TABLE a (id int);'",
	} {
		fakeTool(t, "mysqldump", script)
		if err := dumpMySQL(t.Context(), "/dev/null", "shop", io.Discard); err == nil {
			t.Errorf("%s: half a dump is a good backup", name)
		} else if name == "exit code" && !strings.Contains(err.Error(), "Lost connection") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestMySQLIsKilledDuringTheRestore(t *testing.T) {
	// It has taken all of the dump and dies without a word, before executing it.
	fakeTool(t, "mysql", "cat > /dev/null; kill -9 $$")
	if err := loadMySQL(t.Context(), os.DevNull, "shop", strings.NewReader("INSERT INTO a VALUES (1);\n")); err == nil {
		t.Fatal("reported a complete restore")
	}
	ended := filepath.Join(t.TempDir(), "ended")
	fakeTool(t, "mysql", "cat > /dev/null; echo > "+ended)
	damaged := io.MultiReader(strings.NewReader("INSERT INTO a "), iotest.ErrReader(errors.New("unexpected end")))
	if err := loadMySQL(t.Context(), os.DevNull, "shop", damaged); err == nil || !strings.Contains(err.Error(), "unexpected end") {
		t.Fatalf("the cause is not named: %v", err)
	}
	if _, err := os.Stat(ended); err == nil {
		t.Fatal("mysql saw a normal end after half a statement, and would have executed it")
	}
}

func TestPasswordIsNotOnTheCommandLine(t *testing.T) {
	dir := t.TempDir()
	fakeTool(t, "mysql", `echo "$@" >> `+dir+`/args; `+mysqlAnswers)
	fakeTool(t, "mysqldump", `echo "$@" >> `+dir+`/args; env >> `+dir+`/args; echo '-- Dump completed'`)
	cfg := &Config{
		Timezone: "UTC", TmpDir: t.TempDir(), Local: &LocalConfig{Dir: t.TempDir()}, Retention: Retention{Daily: 1},
		Databases: []Database{{Name: "shop", Server: Server{Host: "db", User: "u", Password: "hunter2"}, Database: "shop"}},
	}
	if err := cfg.check(); err != nil {
		t.Fatal(err)
	}
	store, _ := OpenStore(t.Context(), cfg)
	if err := New(cfg, store, log.New(io.Discard, "", 0)).Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if args := read(t, dir+"/args"); strings.Contains(args, "hunter2") || !strings.Contains(args, "--defaults-file=") {
		t.Errorf("visible to everybody: %s", args)
	}
	if left, _ := filepath.Glob(filepath.Join(cfg.TmpDir, "*", "*", "*")); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}
