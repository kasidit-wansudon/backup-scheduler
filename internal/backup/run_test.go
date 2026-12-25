package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// setup backs up one directory to another.
func setup(t *testing.T, schedule string) (b *Backup, src string, out *bytes.Buffer) {
	t.Helper()
	src, out = t.TempDir(), new(bytes.Buffer)
	write(t, filepath.Join(src, "file"), "content")
	cfg := &Config{
		Schedule: schedule, Timezone: "Asia/Bangkok", TmpDir: t.TempDir(),
		Files:     []Files{{Name: "docs", Path: src}},
		Local:     &LocalConfig{Dir: t.TempDir()},
		Retention: Retention{Daily: 2, Weekly: 1},
	}
	if err := cfg.check(); err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return New(cfg, store, log.New(out, "", 0)), src, out
}

func catalog(t *testing.T, b *Backup) Catalog {
	t.Helper()
	c, err := b.Catalog(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestFailedBackupDeletesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, src, _ := setup(t, "")
		for range 2 {
			if err := b.Run(t.Context()); err != nil {
				t.Fatal(err)
			}
			time.Sleep(24 * time.Hour)
		}
		before := keys(catalog(t, b))
		os.RemoveAll(src)
		for range 5 {
			if err := b.Run(t.Context()); err == nil {
				t.Fatal("no error without a source")
			}
			time.Sleep(24 * time.Hour)
		}
		if after := keys(catalog(t, b)); !slices.Equal(before, after) || len(after) != 3 {
			t.Fatalf("before %v\nafter  %v", before, after)
		}
	})
}

// flaky fails to store in one tier.
type flaky struct {
	Store
	fail Tier
}

func (f flaky) Put(ctx context.Context, key, file, sum string) error {
	if strings.HasPrefix(key, string(f.fail)) {
		return errors.New("disk full")
	}
	return f.Store.Put(ctx, key, file, sum)
}

func TestRotationWaitsForEveryUpload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, _, _ := setup(t, "")
		good := b.store
		for range 7 { // Saturday 1 January 2000 to Friday
			if err := b.Run(t.Context()); err != nil {
				t.Fatal(err)
			}
			time.Sleep(24 * time.Hour)
		}
		if got := len(catalog(t, b)); got != 3 {
			t.Fatalf("%d files, want 2 daily and 1 weekly: %v", got, keys(catalog(t, b)))
		}
		b.store = flaky{good, Weekly}
		time.Sleep(3 * 24 * time.Hour) // a new week
		if err := b.Run(t.Context()); err == nil {
			t.Fatal("the weekly copy is missing and the run is ok")
		}
		if got := len(catalog(t, b)); got != 4 {
			t.Fatalf("deleted old backups although the run failed: %v", keys(catalog(t, b)))
		}
		b.store = good
		time.Sleep(time.Hour)
		if err := b.Run(t.Context()); err != nil {
			t.Fatal(err)
		}
		weekly := catalog(t, b).where(func(o Object) bool { return o.Tier == Weekly })
		if len(weekly) != 1 || b.now().Sub(weekly[0].At) > time.Minute {
			t.Fatalf("the missed weekly copy was not made up for: %v", keys(weekly))
		}
	})
}

func TestDryRunShowsWhatRunDoes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, _, _ := setup(t, "")
		for range 2 {
			b.Run(t.Context())
			time.Sleep(24 * time.Hour)
		}
		before := keys(catalog(t, b))
		var plan bytes.Buffer
		if err := b.Plan(t.Context(), &plan); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(before, keys(catalog(t, b))) {
			t.Fatal("the dry run changed something")
		}
		if err := b.Run(t.Context()); err != nil {
			t.Fatal(err)
		}
		after := keys(catalog(t, b))
		var want []string
		for _, k := range after {
			if !slices.Contains(before, k) {
				want = append(want, "store  "+k)
			}
		}
		for _, k := range before {
			if !slices.Contains(after, k) {
				want = append(want, "delete "+k)
			}
		}
		if got := strings.Split(strings.TrimSpace(plan.String()), "\n"); !slices.Equal(got, want) || len(want) < 2 {
			t.Fatalf("planned %q\ndid     %q", got, want)
		}
	})
}

func TestServeMakesUpForAMissedRunOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, _, _ := setup(t, "0 2 * * *") // the clock starts at 07:00 in Bangkok
		b.cfg.Retention.Daily = 100
		serve := func(d time.Duration) (times []string) {
			before := catalog(t, b)
			ctx, stop := context.WithCancel(t.Context())
			done := make(chan error)
			go func() { done <- b.Serve(ctx) }()
			time.Sleep(d)
			stop()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			for _, o := range catalog(t, b).where(func(o Object) bool { return o.Tier == Daily && !slices.Contains(before, o) }) {
				times = append(times, o.At.Format("01-02 15:04"))
			}
			slices.Sort(times)
			return times
		}
		if got, want := serve(47*time.Hour), []string{"01-01 07:00", "01-02 02:00", "01-03 02:00"}; !slices.Equal(got, want) {
			t.Fatalf("first start: %v, want %v", got, want)
		}
		if got := serve(5 * time.Hour); len(got) != 0 {
			t.Fatalf("a restart made another backup: %v", got)
		}
		time.Sleep(72 * time.Hour) // switched off
		if got, want := serve(time.Hour), []string{"01-06 11:00"}; !slices.Equal(got, want) {
			t.Fatalf("after a pause: %v, want %v", got, want)
		}
	})
}

func TestOnlyOneRunAtATime(t *testing.T) {
	b, _, _ := setup(t, "")
	err := b.locked(func(string) error { return b.Run(t.Context()) })
	if err == nil || !strings.Contains(err.Error(), "running") {
		t.Fatalf("second run: %v", err)
	}
}

func TestLeftoversOfAKilledRunAreRemoved(t *testing.T) {
	b, _, _ := setup(t, "")
	base, err := b.workDir()
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(base, "run", "shop.sql.gz"), "production data")
	if err := b.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(filepath.Join(base, "*")); len(left) != 1 { // the lock
		t.Fatalf("left behind: %v", left)
	}
}

func TestWorkDirPreparedBySomebodyElse(t *testing.T) {
	b, _, _ := setup(t, "")
	base, _ := b.workDir()
	os.Remove(base)
	os.Symlink(t.TempDir(), base)
	if err := b.Run(t.Context()); err == nil {
		t.Fatal("wrote production data through a planted link")
	}
}

func TestDamagedBackupIsNotRestored(t *testing.T) {
	b, _, _ := setup(t, "")
	if err := b.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(b.cfg.Local.Dir, filepath.FromSlash(catalog(t, b).Of("docs")[0].Key))
	content := []byte(read(t, file))
	content[4] ^= 1 // the time field of the gzip header: gzip itself does not notice
	os.WriteFile(file, content, 0o600)
	dst := filepath.Join(t.TempDir(), "out")
	if err := b.RestoreFiles(t.Context(), "docs", "", dst); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Fatalf("restore: %v", err)
	}
	if _, err := os.Stat(dst); err == nil {
		t.Fatal("something was extracted")
	}
	if err := b.Drill(t.Context(), ""); err == nil {
		t.Fatal("the drill passed")
	}
	os.Remove(file + ".sha256")
	if err := b.Drill(t.Context(), ""); err == nil {
		t.Fatal("the drill passed without a checksum")
	}
}

func TestDrillNoticesThatBackupsStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, _, out := setup(t, "0 2 * * *")
		if err := b.Run(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Hour)
		if err := b.Drill(t.Context(), "docs"); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "restores: 1 files") {
			t.Errorf("log: %s", out)
		}
		time.Sleep(48 * time.Hour)
		if err := b.Drill(t.Context(), ""); err == nil || !strings.Contains(err.Error(), "newest backup is from 2000-01-01") {
			t.Fatalf("old backup: %v", err)
		}
		if err := b.Drill(t.Context(), "dcos"); err == nil {
			t.Fatal("a typo in the name passes")
		}
	})
}

func TestStopWhileWriting(t *testing.T) {
	b, _, _ := setup(t, "")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := b.Run(ctx); err == nil {
		t.Fatal("no error")
	}
	if c := catalog(t, b); len(c) != 0 {
		t.Fatalf("stored %v", keys(c))
	}
}

func TestInterruptedCopyIsNotStored(t *testing.T) {
	b, src, _ := setup(t, "")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := b.store.Put(ctx, objectKey(Daily, "docs", b.now(), "tar.gz"), filepath.Join(src, "file"), "sum"); err == nil {
		t.Error("no error")
	}
	if c := catalog(t, b); len(c) != 0 {
		t.Errorf("half a file is listed as a backup: %v", keys(c))
	}
}

func TestUnmountedStoreIsNotCreated(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nas")
	if _, err := OpenStore(t.Context(), &Config{Local: &LocalConfig{Dir: dir}}); err == nil {
		t.Fatal("opened a directory that is not there")
	}
}

func TestDirStoreWritesChecksumFile(t *testing.T) {
	b, _, _ := setup(t, "")
	if err := b.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	o := catalog(t, b).Of("docs")[0]
	file := filepath.Join(b.cfg.Local.Dir, o.Key)
	info, err := os.Stat(file)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("others can read the backup: %v %v", info, err)
	}
	if info.Sys().(*syscall.Stat_t).Nlink != 1 || !strings.HasSuffix(read(t, file+".sha256"), "  "+filepath.Base(file)+"\n") {
		t.Error("checksum file")
	}
	if err := b.store.Delete(t.Context(), o.Key); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(filepath.Join(b.cfg.Local.Dir, "daily", "*")); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

func TestNotify(t *testing.T) {
	var mu sync.Mutex
	got := map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !json.Valid(body) {
			t.Errorf("not JSON: %s", body)
		}
		mu.Lock()
		got[r.URL.Path] = string(body) + r.URL.RawQuery
		mu.Unlock()
		if r.URL.Path == "/robot/send" {
			io.WriteString(w, `{"errcode":310000,"errmsg":"sign not match"}`)
		}
	}))
	defer server.Close()
	b, src, out := setup(t, "")
	b.cfg.Notify = NotifyConfig{SlackWebhook: server.URL + "/slack", DingTalkWebhook: server.URL + "/robot/send?access_token=tk", DingTalkSecret: "SEC1",
		On: []string{"failure"}}
	if err := b.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("a success was reported: %v", got)
	}
	os.RemoveAll(src)
	b.Run(t.Context())
	if !strings.Contains(got["/slack"], "FAILED") || !strings.Contains(got["/slack"], "docs") {
		t.Errorf("slack: %s", got["/slack"])
	}
	if m := got["/robot/send"]; !strings.Contains(m, `"msgtype":"text"`) || !strings.Contains(m, "&timestamp=") || !strings.Contains(m, "&sign=") {
		t.Errorf("dingtalk: %s", m)
	}
	if !strings.Contains(out.String(), "dingtalk: refused: 310000") {
		t.Errorf("DingTalk refused the message with status 200 and nobody was told: %s", out)
	}
}

func TestWebhookAddressStaysOutOfTheLog(t *testing.T) {
	b, _, out := setup(t, "")
	b.cfg.Notify.SlackWebhook = "http://127.0.0.1:1/services/T0/B0/hunter2"
	if err := b.Run(t.Context()); err != nil {
		t.Fatalf("a chat that is down made the backup fail: %v", err)
	}
	b.cfg.Notify.SlackWebhook = "http://bad host/hunter2"
	b.notify("backup", nil)
	if s := out.String(); !strings.Contains(s, "slack: ") || strings.Contains(s, "hunter2") {
		t.Fatalf("log: %s", s)
	}
}
