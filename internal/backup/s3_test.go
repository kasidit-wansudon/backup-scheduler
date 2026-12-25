package backup

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
)

// fakeS3 is gofakes3 in this process, behind a hook that sees every request.
func fakeS3(t *testing.T, hook func(w http.ResponseWriter, r *http.Request) (handled bool)) *Config {
	t.Helper()
	backend := s3mem.New()
	if err := backend.CreateBucket("bucket"); err != nil {
		t.Fatal(err)
	}
	fake := gofakes3.New(backend, gofakes3.WithLogger(gofakes3.DiscardLog())).Server()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hook == nil || !hook(w, r) {
			fake.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_CONFIG_FILE", os.DevNull)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", os.DevNull)
	src := t.TempDir()
	write(t, filepath.Join(src, "file"), "content")
	cfg := &Config{
		Timezone: "UTC", TmpDir: t.TempDir(), Files: []Files{{Name: "docs", Path: src}}, Retention: Retention{Daily: 1, Weekly: 1},
		S3: &S3Config{Bucket: "bucket", Region: "ap-southeast-1", Prefix: "backups/", Encrypt: true, Endpoint: server.URL, PathStyle: true},
	}
	if err := cfg.check(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func open3(t *testing.T, cfg *Config) *Backup {
	t.Helper()
	store, err := OpenStore(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return New(cfg, store, log.New(io.Discard, "", 0))
}

func TestS3RoundTrip(t *testing.T) {
	var mu sync.Mutex
	encryption := map[string]string{}
	cfg := fakeS3(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPut {
			mu.Lock()
			encryption[r.URL.Path] += r.Header.Get("X-Amz-Server-Side-Encryption")
			mu.Unlock()
		}
		return false
	})
	b := open3(t, cfg)
	if err := b.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Files next to our prefix belong to somebody else, whatever they are called.
	other := open3(t, func() *Config { c := *cfg; s := *cfg.S3; s.Prefix = ""; c.S3 = &s; return &c }())
	if err := other.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	c := catalog(t, b)
	if len(c) != 2 || !strings.HasPrefix(c[0].Key, "daily/docs_") {
		t.Fatalf("stored %v", keys(c))
	}
	if got := encryption["/bucket/backups/"+c[0].Key]; got != "AES256" {
		t.Errorf("server-side encryption: %q", got)
	}
	dst := filepath.Join(t.TempDir(), "out")
	if err := b.RestoreFiles(t.Context(), "docs", "", dst); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(dst, "file")); got != "content" {
		t.Errorf("restored %q", got)
	}
	if err := b.Drill(t.Context(), ""); err != nil {
		t.Error(err)
	}

	link, err := b.URL(t.Context(), "docs", "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if body, _ := io.ReadAll(res.Body); len(body) == 0 || int64(len(body)) != c[0].Size || !strings.Contains(link, "X-Amz-Expires=3600") {
		t.Errorf("link %s: %s, %d bytes", link, res.Status, len(body))
	}
	for _, valid := range []time.Duration{0, -time.Hour, 169 * time.Hour} {
		if _, err := b.URL(t.Context(), "docs", "", valid); err == nil {
			t.Errorf("a link for %v, which S3 refuses", valid)
		}
	}
	if err := b.store.Delete(t.Context(), c[0].Key); err != nil {
		t.Fatal(err)
	}
	if left := catalog(t, b); len(left) != 1 {
		t.Errorf("after delete: %v", keys(left))
	}
}

func TestS3ListReadsAllPages(t *testing.T) {
	// A bucket with more than 1000 files is where a missing second page would
	// make rotation and "the newest backup" wrong.
	b := open3(t, fakeS3(t, nil))
	file := filepath.Join(t.TempDir(), "x")
	write(t, file, "x")
	start := time.Date(2020, 1, 1, 2, 0, 0, 0, time.UTC)
	for i := range 1005 {
		if err := b.store.Put(t.Context(), objectKey(Daily, "docs", start.AddDate(0, 0, i), "tar.gz"), file, "sum"); err != nil {
			t.Fatal(err)
		}
	}
	c := catalog(t, b)
	if len(c) != 1005 || c.Of("docs")[0].At != start.AddDate(0, 0, 1004) {
		t.Fatalf("%d objects, newest %v", len(c), c.Of("docs")[0].At)
	}
}

func TestS3LargeFileInParts(t *testing.T) {
	var mu sync.Mutex
	parts, aborted := 0, 0
	ctx, stop := context.WithCancel(t.Context())
	var secondPart func(w http.ResponseWriter)
	cfg := fakeS3(t, func(w http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodDelete && r.URL.Query().Has("uploadId") {
			aborted++
		}
		if n := r.URL.Query().Get("partNumber"); n != "" {
			parts++
			if secondPart != nil && n == "2" {
				secondPart(w)
				return true
			}
		}
		return false
	})
	b := open3(t, cfg)
	file := filepath.Join(t.TempDir(), "big")
	sum, _, err := compress(file, func(w io.Writer) error {
		_, err := io.CopyN(w, noise{}, 20<<20)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	key := objectKey(Daily, "docs", time.Now(), "tar.gz")
	if err := b.store.Put(t.Context(), key, file, sum); err != nil {
		t.Fatal(err)
	}
	if parts < 2 {
		t.Errorf("%d parts", parts)
	}
	if err := fetch(t.Context(), b.store, key, filepath.Join(t.TempDir(), "back")); err != nil {
		t.Error(err)
	}

	refuse := func(w http.ResponseWriter) {
		http.Error(w, "<Error><Code>AccessDenied</Code></Error>", http.StatusForbidden)
	}
	for i, fail := range []func(http.ResponseWriter){refuse, func(w http.ResponseWriter) { stop(); refuse(w) }} { // the second one is Ctrl-C
		mu.Lock()
		secondPart, aborted = fail, 0
		mu.Unlock()
		key = objectKey(Daily, "docs", time.Now().Add(time.Duration(i+1)*time.Hour), "tar.gz")
		if err := b.store.Put(ctx, key, file, sum); err == nil {
			t.Error("a part is missing and the upload is ok")
		}
		mu.Lock()
		if aborted != 1 {
			t.Errorf("%d: the uploaded parts stay and cost money: %d aborts", i, aborted)
		}
		mu.Unlock()
		if c := catalog(t, b); len(c) != 1 {
			t.Errorf("half an upload is listed: %v", keys(c))
		}
	}
}

// noise does not compress.
type noise struct{}

var state uint64 = 1

func (noise) Read(p []byte) (int, error) {
	for i := range p {
		state ^= state << 13
		state ^= state >> 7
		state ^= state << 17
		p[i] = byte(state)
	}
	return len(p), nil
}
