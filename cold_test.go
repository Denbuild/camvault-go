package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func coldFixture(t *testing.T) (string, os.FileInfo) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "archive", "20261208T120000Z-7")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "000000001.ts")
	b, e := os.ReadFile("testdata/cold.ts")
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(p, b, 0600); e != nil {
		t.Fatal(e)
	}
	old := time.Now().Add(-2 * time.Hour)
	if e = os.Chtimes(p, old, old); e != nil {
		t.Fatal(e)
	}
	st, e := os.Stat(p)
	if e != nil {
		t.Fatal(e)
	}
	return p, st
}
func coldReport(t *testing.T, p string, st os.FileInfo) []byte {
	t.Helper()
	b, e := json.Marshal(map[string]any{"version": 1, "segment": st.Name(), "size_bytes": st.Size(), "mtime_ns": st.ModTime().UnixNano(), "started_at": st.ModTime().Add(-3 * time.Second), "duration_seconds": 3, "samples": 3, "events": []any{}})
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(p[:len(p)-3]+".json", b, 0600); e != nil {
		t.Fatal(e)
	}
	return b
}
func TestColdPublication(t *testing.T) {
	p, st := coldFixture(t)
	b := coldReport(t, p, st)
	if e := compressCold(context.Background(), p, time.Now(), defaultCold()); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(p); !os.IsNotExist(e) {
		t.Fatal("raw still present", e)
	}
	base := p[:len(p)-3]
	out, e := os.Stat(base + ".mp4")
	if e != nil || out.Size() >= st.Size() || !out.ModTime().Equal(st.ModTime()) {
		t.Fatal(out, e)
	}
	s, d, e := probeCold(context.Background(), base+".mp4", "mov")
	if e != nil || s.Width != 160 || s.Height != 96 || s.Frames != "24" || d != 3 || s.Codec != "h264" {
		t.Fatal("wrong video", s, d, e)
	}
	t.Logf("%d B -> %d B, %dx%d H.264, %s frames / %.3fs", st.Size(), out.Size(), s.Width, s.Height, s.Frames, d)
	report, e := os.ReadFile(base + ".json")
	if e != nil || string(report) != string(b) {
		t.Fatal("report changed", e)
	}
}
func TestColdAPIAndRetention(t *testing.T) {
	p, st := coldFixture(t)
	coldReport(t, p, st)
	base := strings.TrimSuffix(p, ".ts")
	if e := compressCold(context.Background(), p, time.Now(), defaultCold()); e != nil {
		t.Fatal(e)
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(p)))
	session := "/archive/" + filepath.Base(filepath.Dir(p)) + "/"
	h := newHandler(root, "pw")
	for _, tc := range []struct {
		path           string
		auth           bool
		code           int
		mime, contains string
	}{{session, false, 401, "", ""}, {session, true, 200, "application/json", "000000001.mp4"}, {session + "000000001.mp4", false, 401, "", ""}, {session + "000000001.mp4", true, 200, "video/mp4", ""}} {
		r := httptest.NewRequest("GET", tc.path, nil)
		if tc.auth {
			r.SetBasicAuth("camera", "pw")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.code || !strings.HasPrefix(w.Header().Get("Content-Type"), tc.mime) || !strings.Contains(w.Body.String(), tc.contains) {
			t.Errorf("%s: %d %s", tc.path, w.Code, w.Header().Get("Content-Type"))
		}
	}
	if e := prune(root, st.ModTime().Add(183*24*time.Hour+time.Second)); e != nil {
		t.Fatal(e)
	}
	for _, ext := range []string{".mp4", ".json"} {
		if _, e := os.Stat(base + ext); !os.IsNotExist(e) {
			t.Fatal("not expired", ext, e)
		}
	}
}
func TestColdIndexAndGuards(t *testing.T) {
	p, st := coldFixture(t)
	root := filepath.Dir(filepath.Dir(filepath.Dir(p)))
	hot := map[string]time.Time{}
	if e := pruneIndexed(root, time.Now(), hot); e != nil {
		t.Fatal(e)
	}
	if len(hot) != 1 || !hot[p].Equal(st.ModTime()) {
		t.Fatal(hot)
	}
	c := defaultCold()
	processHot(context.Background(), hot, time.Now(), c)
	if _, ok := hot[p]; !ok {
		t.Fatal("lost unanalysed candidate")
	}
	b := coldReport(t, p, st)
	side := strings.TrimSuffix(p, ".ts") + ".json"
	for _, doc := range []string{"{", strings.Replace(string(b), "000000001.ts", "000000002.ts", 1), strings.Replace(string(b), "\"events\":[]", "\"events\":null", 1), strings.Replace(string(b), "\"events\":[]", "\"events\":[{}]", 1)} {
		if e := os.WriteFile(side, []byte(doc), 0600); e != nil {
			t.Fatal(e)
		}
		processHot(context.Background(), hot, time.Now(), c)
		if _, e := os.Stat(p); e != nil {
			t.Fatal("discarded raw", doc, e)
		}
	}
	coldReport(t, p, st)
	processHot(context.Background(), hot, st.ModTime().Add(time.Hour), c)
	if _, e := os.Stat(p); e != nil {
		t.Fatal("early conversion", e)
	}
	processHot(context.Background(), hot, time.Now(), c)
	if len(hot) != 0 {
		t.Fatal("cold file remains indexed")
	}
}
func TestColdSettings(t *testing.T) {
	t.Setenv("CAMVAULT_COLD_FPS", "4")
	t.Setenv("CAMVAULT_COLD_HEIGHT", "360")
	t.Setenv("CAMVAULT_COLD_KBPS", "99")
	c, e := coldSettings()
	if e != nil || c != (coldConfig{360, 4, 99}) {
		t.Fatal(c, e)
	}
	t.Setenv("CAMVAULT_COLD_FPS", "0")
	if _, e := coldSettings(); e == nil {
		t.Fatal("accepted 0 fps")
	}
}
func TestColdRejectsIncompleteReports(t *testing.T) {
	p, st := coldFixture(t)
	b := coldReport(t, p, st)
	side := strings.TrimSuffix(p, ".ts") + ".json"
	for _, tc := range []string{"duration_seconds", "started_at", "error"} {
		var obj map[string]json.RawMessage
		if e := json.Unmarshal(b, &obj); e != nil {
			t.Fatal(e)
		}
		if tc == "error" {
			obj[tc] = json.RawMessage(`"failed"`)
		} else {
			delete(obj, tc)
		}
		bad, e := json.Marshal(obj)
		if e != nil {
			t.Fatal(e)
		}
		if e = os.WriteFile(side, bad, 0600); e != nil {
			t.Fatal(e)
		}
		if coldApproved(side, st) {
			t.Errorf("accepted %s", tc)
		}
	}
}
func TestColdProtectsLivePlaylist(t *testing.T) {
	p, st := coldFixture(t)
	coldReport(t, p, st)
	dir := filepath.Dir(p)
	playlist := filepath.Join(filepath.Dir(filepath.Dir(dir)), "live.m3u8")
	if e := os.WriteFile(playlist, []byte("#EXTM3U\n/archive/"+filepath.Base(dir)+"/"+filepath.Base(p)+"\n"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := compressCold(context.Background(), p, time.Now(), defaultCold()); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(p); e != nil {
		t.Fatal("playlist now has a dangling URI", e)
	}
}
func TestColdInvalidSourceKeepsOriginal(t *testing.T) {
	p, _ := coldFixture(t)
	if e := os.Truncate(p, 42); e != nil {
		t.Fatal(e)
	}
	old := time.Now().Add(-2 * time.Hour)
	if e := os.Chtimes(p, old, old); e != nil {
		t.Fatal(e)
	}
	st, e := os.Stat(p)
	if e != nil {
		t.Fatal(e)
	}
	coldReport(t, p, st)
	mp4 := strings.TrimSuffix(p, ".ts") + ".mp4"
	if e = os.WriteFile(mp4, []byte("old invalid archive"), 0600); e != nil {
		t.Fatal(e)
	}
	if e = compressCold(context.Background(), p, time.Now(), defaultCold()); e == nil {
		t.Fatal("invalid input accepted")
	}
	if _, e = os.Stat(p); e != nil {
		t.Fatal(e)
	}
}
func TestColdAlreadySmall(t *testing.T) {
	p, _ := coldFixture(t)
	b, e := os.ReadFile("testdata/cold-small.ts")
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(p, b, 0600); e != nil {
		t.Fatal(e)
	}
	mtime := time.Now().Add(-2 * time.Hour)
	if e = os.Chtimes(p, mtime, mtime); e != nil {
		t.Fatal(e)
	}
	st, e := os.Stat(p)
	if e != nil {
		t.Fatal(e)
	}
	coldReport(t, p, st)
	if e = compressCold(context.Background(), p, time.Now(), defaultCold()); e != nil {
		t.Fatal(e)
	}
	dest := strings.TrimSuffix(p, ".ts") + ".mp4"
	out, e := os.Stat(dest)
	if e != nil || out.Size() >= st.Size() {
		t.Fatal(out, e)
	}
	if _, e = os.Stat(p); !os.IsNotExist(e) {
		t.Fatal("kept original", e)
	}
	t.Logf("already-small: %d B -> %d B", st.Size(), out.Size())
}
func TestColdDurationMismatch(t *testing.T) {
	p, st := coldFixture(t)
	b := coldReport(t, p, st)
	side := strings.TrimSuffix(p, ".ts") + ".json"
	bad := strings.Replace(string(b), `"duration_seconds":3`, `"duration_seconds":30`, 1)
	if e := os.WriteFile(side, []byte(bad), 0600); e != nil {
		t.Fatal(e)
	}
	if e := compressCold(context.Background(), p, time.Now(), defaultCold()); e == nil {
		t.Fatal("wrong report duration accepted")
	}
	if _, e := os.Stat(p); e != nil {
		t.Fatal(e)
	}
}
func TestColdCrashTempAndAnalyticsLock(t *testing.T) {
	p, st := coldFixture(t)
	coldReport(t, p, st)
	root := filepath.Dir(filepath.Dir(filepath.Dir(p)))
	tmp := filepath.Join(filepath.Dir(p), ".cold-123456.tmp")
	if e := os.WriteFile(tmp, []byte("incomplete"), 0600); e != nil {
		t.Fatal(e)
	}
	f, e := os.Open(p)
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	if e = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); e != nil {
		t.Fatal(e)
	}
	if e = compressCold(context.Background(), p, time.Now(), defaultCold()); e == nil {
		t.Fatal("ignored analysis lock")
	}
	if e = prune(root, st.ModTime().Add(184*24*time.Hour)); e != nil {
		t.Fatal(e)
	}
	if _, e = os.Stat(p); e != nil {
		t.Fatal("pruned during analysis", e)
	}
	if _, e = os.Stat(tmp); !os.IsNotExist(e) {
		t.Fatal("crash debris retained", e)
	}
}
func TestColdIndexRefusesSymlinkArchive(t *testing.T) {
	p, _ := coldFixture(t)
	root := t.TempDir()
	if e := os.Symlink(filepath.Dir(filepath.Dir(p)), filepath.Join(root, "archive")); e != nil {
		t.Fatal(e)
	}
	hot := map[string]time.Time{}
	if e := pruneIndexed(root, time.Now(), hot); e == nil || len(hot) != 0 {
		t.Fatal("indexed files outside data root", hot, e)
	}
}
