package backup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func load(t *testing.T, text string) (*Config, error) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "backup.yaml")
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadConfig(file)
}

const minimal = `
files: [{name: docs, path: /srv/docs}]
local: {dir: /backups}
retention: {daily: 7}
`

func TestPasswordCannotChangeTheFile(t *testing.T) {
	for _, password := range []string{`a"b: #c`, "null", "12345", "x\n  database: other", "'", "${HOME}"} {
		t.Setenv("TEST_DB_PASSWORD", password)
		c, err := load(t, minimal+`
databases:
  - name: shop
    host: db
    user: backup
    password: ${TEST_DB_PASSWORD}
    database: shop
`)
		if strings.Contains(password, "\n") {
			if err == nil {
				t.Errorf("a password with a line break was accepted, it could add options for mysqldump")
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", password, err)
		} else if got := c.Databases[0]; got.Password != password || got.Database != "shop" {
			t.Errorf("%q became %+v", password, got)
		}
	}
}

func TestConfigReportsEveryProblem(t *testing.T) {
	_, err := load(t, `
schedule: "61 2 * * *"
timezone: Asia/Bangkokk
databases:
  - {name: "a/../b", host: db, user: u, database: "x; DROP"}
  - {name: Docs, database: shop}
files: [{name: docs, path: /srv, exclude: ["[a"]}]
s3: {bucket: b}
local: {dir: /b}
retention: {weekly: -1}
notify: {on: [sucess]}
`)
	if err == nil {
		t.Fatal("accepted")
	}
	for _, want := range []string{"schedule", "timezone", "a/../b", "x; DROP", "host is missing", "user is missing", "used twice",
		"[a", "exactly one of s3 and local", "daily must be", "negative", "sucess"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("does not mention %q:\n%v", want, err)
		}
	}
}

func TestConfigRefusesTyposAndUnsetVariables(t *testing.T) {
	if _, err := load(t, strings.Replace(minimal, "daily", "dayly", 1)); err == nil || !strings.Contains(err.Error(), "dayly") {
		t.Errorf("typo: %v", err)
	}
	if _, err := load(t, minimal+"notify: {slack_webhook: \"${TEST_NOT_SET}\"}\n"); err == nil || !strings.Contains(err.Error(), "TEST_NOT_SET") {
		t.Errorf("variable: %v", err)
	}
	if _, err := load(t, "schedule: \"0 2 30 2 *\"\n"+minimal); err == nil || !strings.Contains(err.Error(), "never comes") {
		t.Errorf("30 February, serve would back up without a pause: %v", err)
	}
	if _, err := load(t, minimal); err != nil {
		t.Errorf("minimal: %v", err)
	}
}
