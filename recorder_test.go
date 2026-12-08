package main

import (
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHTTPBoundary(t *testing.T) {
	d := t.TempDir()
	s := "20261208T120000Z-123"
	os.MkdirAll(filepath.Join(d, "archive", s), 0700)
	os.WriteFile(filepath.Join(d, "archive", s, "000000001.ts"), []byte("segment"), 0600)
	os.WriteFile(filepath.Join(d, "live.m3u8"), []byte("#EXTM3U"), 0600)
	os.WriteFile(filepath.Join(d, "archive", s, "000000001.json"), []byte("{}\n"), 0600)
	h := newHandler(d, "unit-test")
	for _, tc := range []struct {
		path, method, pass string
		code               int
		body               string
	}{{"/live.m3u8", "GET", "", 401, ""}, {"/events", "GET", "bad", 401, ""}, {"/live.m3u8", "GET", "unit-test", 200, "#EXTM3U"}, {"/events/" + s + "/000000001.json", "GET", "unit-test", 200, "{}"}, {"/events", "POST", "unit-test", 405, ""}, {"/archive/" + s + "/000000001.ts", "GET", "unit-test", 200, "segment"}, {"/archive/" + s + "/", "GET", "unit-test", 200, "000000001.ts"}, {"/archive/" + s + "/000000001.ts.tmp", "GET", "unit-test", 404, ""}, {"/archive/../events.jsonl", "GET", "unit-test", 404, ""}} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		if tc.pass != "" {
			r.SetBasicAuth("camera", tc.pass)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.body) {
			t.Errorf("%s %s: %d %q", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
}
func TestRetention(t *testing.T) {
	d := t.TempDir()
	dir := filepath.Join(d, "archive", "20261208T120000Z-123")
	os.MkdirAll(dir, 0700)
	now := time.Now()
	for _, name := range []string{"000000001.ts", "000000001.json", "000000002.ts", "unrelated.txt"} {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(name), 0600)
		if name != "000000002.ts" {
			old := now.Add(-184 * 24 * time.Hour)
			os.Chtimes(p, old, old)
		}
	}
	if err := prune(d, now); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"000000001.ts", "000000001.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatal(name, err)
		}
	}
	for _, name := range []string{"000000002.ts", "unrelated.txt"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatal(name, err)
		}
	}
}
func TestRecordingFixture(t *testing.T) {
	if os.Getenv("CAMVAULT_FIXTURE") != "1" {
		t.Skip("opt-in bounded media test")
	}
	d := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	fixture := filepath.Join(d, "fixture.mp4")
	c := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=128x96:rate=5", "-t", "32", "-threads", "1", "-c:v", "libx264", "-g", "5", fixture)
	if b, e := c.CombinedOutput(); e != nil {
		t.Fatalf("%v: %s", e, b)
	}
	if err := recordOnce(ctx, d, []string{"-i", fixture}); err != nil {
		t.Fatal(err)
	}
	b, e := os.ReadFile(filepath.Join(d, "live.m3u8"))
	if e != nil {
		t.Fatal(e)
	}
	count := 0
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "/archive/") {
			p := filepath.Join(d, line)
			cmd := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=codec_name", "-of", "csv=p=0", p)
			out, e := cmd.CombinedOutput()
			if e != nil || !strings.Contains(string(out), "h264") {
				files, _ := filepath.Glob(filepath.Join(d, "archive", "*", "*"))
				t.Fatal(line, e, string(out), files)
			}
			count++
		}
	}
	archive, err := filepath.Glob(filepath.Join(d, "archive", "*", "*.ts"))
	if err != nil || len(archive) != 8 || count != 6 {
		t.Fatalf("archive=%d live=%d err=%v", len(archive), count, err)
	}
	partial, _ := filepath.Glob(filepath.Join(d, "archive", "*", "*.tmp"))
	if len(partial) != 0 {
		t.Fatal(partial)
	}
}
func TestSettings(t *testing.T) {
	t.Setenv("LISTEN_ADDR", "")
	t.Setenv("HTTP_PASSWORD", "")
	t.Setenv("RTSP_URL", "rtsp://127.0.0.1/feed")
	t.Setenv("DATA_DIR", t.TempDir())
	if _, err := settings(); err == nil {
		t.Fatal("empty password accepted")
	}
	t.Setenv("HTTP_PASSWORD", "fixture-only")
	cfg, err := settings()
	if err != nil || cfg.addr != "127.0.0.1:8080" {
		t.Fatal(cfg.addr, err)
	}
	t.Setenv("RTSP_URL", "file:///etc/passwd")
	if _, err = settings(); err == nil {
		t.Fatal("accepted non-RTSP input")
	}
}
func TestRetryStopsWithContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	calls := 0
	retryRecording(ctx, time.Millisecond, func() error {
		calls++
		if calls == 3 {
			cancel()
		}
		return os.ErrNotExist
	})
	if calls != 3 {
		t.Fatal(calls)
	}
}
