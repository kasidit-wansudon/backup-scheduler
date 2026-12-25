// Package backup dumps databases and directories, stores them, rotates the old
// copies, restores them, and proves that a restore works.
package backup

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
	"go.yaml.in/yaml/v3"
)

type Config struct {
	Schedule string `yaml:"schedule"`
	Timezone string `yaml:"timezone"`
	TmpDir   string `yaml:"tmp_dir"`

	Databases []Database `yaml:"databases"`
	Files     []Files    `yaml:"files"`

	S3    *S3Config    `yaml:"s3"`
	Local *LocalConfig `yaml:"local"`

	Retention Retention    `yaml:"retention"`
	Drill     *Server      `yaml:"drill"`
	Notify    NotifyConfig `yaml:"notify"`

	cron cron.Schedule
	loc  *time.Location
}

// Server is a MySQL server and a login on it.
type Server struct {
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	User     string `yaml:"user"`
	Password string `yaml:"password"`
	SSLMode  string `yaml:"ssl_mode"`
}

type Database struct {
	Name     string `yaml:"name"`
	Server   `yaml:",inline"`
	Database string `yaml:"database"`
}

type Files struct {
	Name    string   `yaml:"name"`
	Path    string   `yaml:"path"`
	Exclude []string `yaml:"exclude"`
}

type S3Config struct {
	Bucket    string `yaml:"bucket"`
	Region    string `yaml:"region"`
	Prefix    string `yaml:"prefix"`
	Encrypt   bool   `yaml:"encrypt"`
	KMSKey    string `yaml:"kms_key"`
	Endpoint  string `yaml:"endpoint"`
	PathStyle bool   `yaml:"path_style"`
}

type LocalConfig struct {
	Dir string `yaml:"dir"`
}

// Retention counts days, weeks and months that have a backup, not files.
type Retention struct {
	Daily   int `yaml:"daily"`
	Weekly  int `yaml:"weekly"`
	Monthly int `yaml:"monthly"`
}

type NotifyConfig struct {
	SlackWebhook    string   `yaml:"slack_webhook"`
	DingTalkWebhook string   `yaml:"dingtalk_webhook"`
	DingTalkSecret  string   `yaml:"dingtalk_secret"`
	On              []string `yaml:"on"`
}

// LoadConfig reads a file, fills in ${VARIABLES} and checks everything that can
// be checked without a connection. All problems are reported at once.
func LoadConfig(file string) (*Config, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var tree yaml.Node
	if err := yaml.Unmarshal(raw, &tree); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if err := expand(&tree); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if raw, err = yaml.Marshal(&tree); err != nil {
		return nil, err
	}
	c := &Config{Timezone: "UTC", TmpDir: os.TempDir()}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true) // a typo in "retention" must not become "keep nothing"
	if err := dec.Decode(c); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if err := c.check(); err != nil {
		return nil, fmt.Errorf("%s:\n%w", file, err)
	}
	return c, nil
}

var variable = regexp.MustCompile(`\$\{(\w+)\}`)

// expand works on the parsed values, not on the text of the file, so that a
// password with a quote, a colon or a # in it cannot change the meaning.
func expand(n *yaml.Node) error {
	var errs []error
	if n.Kind == yaml.ScalarNode && variable.MatchString(n.Value) {
		n.Value = variable.ReplaceAllStringFunc(n.Value, func(m string) string {
			name := variable.FindStringSubmatch(m)[1]
			v, ok := os.LookupEnv(name)
			if !ok {
				errs = append(errs, fmt.Errorf("line %d: environment variable %s is not set", n.Line, name))
			}
			return v
		})
	}
	for _, child := range n.Content {
		errs = append(errs, expand(child))
	}
	return errors.Join(errs...)
}

var (
	sourceName   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	databaseName = regexp.MustCompile(`^[0-9A-Za-z_$][0-9A-Za-z_$-]*$`)
)

func (c *Config) check() error {
	var errs []error
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf("  "+format, args...)) }

	var err error
	if c.loc, err = time.LoadLocation(c.Timezone); err != nil {
		bad("timezone: %v", err)
	}
	if c.Schedule != "" {
		if c.cron, err = cron.ParseStandard(c.Schedule); err != nil {
			bad("schedule: %v", err)
		} else if c.cron.Next(time.Now()).IsZero() {
			bad("schedule: %q never comes", c.Schedule) // such as 30 February
		}
	}

	seen := map[string]bool{}
	name := func(kind string, i int, n string) string {
		where := fmt.Sprintf("%s[%d] %s", kind, i, n)
		if !sourceName.MatchString(n) {
			bad("%s: name must consist of letters, digits, '.', '_' and '-'", where)
		}
		if key := strings.ToLower(n); seen[key] {
			bad("%s: name is used twice", where)
		} else {
			seen[key] = true
		}
		return where
	}
	for i := range c.Databases {
		d := &c.Databases[i]
		where := name("databases", i, d.Name)
		if !databaseName.MatchString(d.Database) {
			bad("%s: database %q is empty or not a plain name", where, d.Database)
		}
		for _, p := range d.Server.check() {
			bad("%s: %s", where, p)
		}
	}
	for i, f := range c.Files {
		where := name("files", i, f.Name)
		if f.Path == "" {
			bad("%s: path is missing", where)
		}
		for _, pattern := range f.Exclude {
			if _, err := path.Match(pattern, ""); err != nil {
				bad("%s: exclude %q: %v", where, pattern, err)
			}
		}
	}
	if len(seen) == 0 {
		bad("nothing to back up: databases and files are both empty")
	}

	switch {
	case (c.S3 == nil) == (c.Local == nil):
		bad("exactly one of s3 and local is needed")
	case c.S3 != nil && c.S3.Bucket == "":
		bad("s3: bucket is missing")
	case c.Local != nil && c.Local.Dir == "":
		bad("local: dir is missing")
	}
	if c.Retention.Daily < 1 {
		bad("retention: daily must be at least 1")
	}
	if c.Retention.Weekly < 0 || c.Retention.Monthly < 0 {
		bad("retention: weekly and monthly cannot be negative")
	}
	if c.Drill != nil {
		for _, p := range c.Drill.check() {
			bad("drill: %s", p)
		}
	}
	for _, on := range c.Notify.On {
		if !slices.Contains([]string{"success", "failure"}, on) {
			bad("notify: on: %q is neither success nor failure", on)
		}
	}
	return errors.Join(errs...)
}

func (s *Server) check() (problems []string) {
	if s.Host == "" {
		problems = append(problems, "host is missing")
	}
	if s.User == "" {
		problems = append(problems, "user is missing")
	}
	if strings.ContainsAny(s.Host+s.User+s.Password+s.SSLMode, "\r\n\x00") {
		problems = append(problems, "host, user and password cannot contain a line break")
	}
	if s.Port == 0 {
		s.Port = 3306
	}
	return problems
}
