package main

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

const timelineSession = "20260101T000000Z-2"

func timelineFixture(t *testing.T, root, session string, seq int, start string, duration float64, samples int, events string) {
	t.Helper()
	dir := filepath.Join(root, "archive", session)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"segment":"%09d.ts","started_at":"2026-01-01T%sZ","duration_seconds":%v,"samples":%d,"events":[%s]}`, seq, start, duration, samples, events)
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%09d.json", seq)), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

type timelineWire struct {
	Complete bool
	Gaps     []struct{ Start, End string }
	Tracks   []struct {
		Start, End, Class string
		Duration          float64 `json:"duration_seconds"`
	}
}

func timelineRead(t *testing.T, root, from, to string) (result timelineWire) {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/timeline?from=2026-01-01T"+from+"Z&to=2026-01-01T"+to+"Z", nil)
	req.SetBasicAuth("camera", "pw")
	newHandler(root, "pw").ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return
}
func TestTimelineAdjacentObjects(t *testing.T) {
	root := t.TempDir()
	a := `{"sample":0,"label":"person","box":[0,0,0.4,0.5]}`
	b := `{"sample":0,"label":"person","box":[0.25,0,0.65,0.5]}`
	c := `{"sample":0,"label":"car","box":[0,0,0.4,0.5]}`
	for i, start := range []string{"00:29:59", "00:30:00"} {
		events := a + "," + b + "," + c
		if i == 1 {
			events = b + "," + a + "," + c
		}
		timelineFixture(t, root, timelineSession, i, start, 1, 1, events)
	}
	got := timelineRead(t, root, "00:29:59.5", "00:30:01")
	if !got.Complete || len(got.Tracks) != 3 || len(got.Gaps) != 0 {
		t.Fatalf("%+v", got)
	}
	classes := map[string]int{}
	for _, tr := range got.Tracks {
		classes[tr.Class]++
		if tr.Duration != 1.5 || tr.Start != "2026-01-01T00:29:59.5Z" || tr.End != "2026-01-01T00:30:01Z" {
			t.Fatal(tr)
		}
	}
	if classes["person"] != 2 || classes["car"] != 1 {
		t.Fatal(classes)
	}
}
func TestTimelineCoverageAndReconnect(t *testing.T) {
	root := t.TempDir()
	const person = `{"sample":0,"label":"person","box":[0,0,1,1]}`
	timelineFixture(t, root, timelineSession, 1, "00:00:00", 1, 1, person)
	timelineFixture(t, root, timelineSession, 3, "00:00:02", 1, 1, person)
	timelineFixture(t, root, "20260101T000003Z-8", 0, "00:00:03", 1, 1, person)
	timelineFixture(t, root, "20260101T000003Z-8", 1, "00:00:04", 2, 1, "")
	timelineFixture(t, root, "20260101T000003Z-8", 2, "00:00:06", 1, 1, `{"sample":0,"label":"person","box":[0,0,1,1,99]}`)
	got := timelineRead(t, root, "00:00:00", "00:00:07")
	if got.Complete || len(got.Tracks) != 3 || len(got.Gaps) != 2 {
		t.Fatalf("%+v", got)
	}
	if got.Gaps[0].Start != "2026-01-01T00:00:01Z" || got.Gaps[0].End != "2026-01-01T00:00:02Z" || got.Gaps[1].Start != "2026-01-01T00:00:05Z" || got.Gaps[1].End != "2026-01-01T00:00:07Z" {
		t.Fatal(got.Gaps)
	}
}
func TestTimelineClockJitterDoesNotCountAsObservation(t *testing.T) {
	root := t.TempDir()
	const d = `{"sample":0,"label":"car","box":[0,0,1,1]}`
	timelineFixture(t, root, timelineSession, 1, "00:00:00", 1, 1, d)
	timelineFixture(t, root, timelineSession, 2, "00:00:01.040", 1, 1, d)
	timelineFixture(t, root, timelineSession, 3, "00:00:03", 1, 1, d)
	got := timelineRead(t, root, "00:00:00", "00:00:04")
	if got.Complete || len(got.Gaps) != 2 || len(got.Tracks) != 2 || got.Tracks[0].Duration != 2 || got.Tracks[0].End != "2026-01-01T00:00:02.04Z" {
		t.Fatalf("%+v", got)
	}
}
func TestTimelineAuthAndUnknownCoverage(t *testing.T) {
	root := t.TempDir()
	req := httptest.NewRequest("GET", "/timeline", nil)
	w := httptest.NewRecorder()
	newHandler(root, "pw").ServeHTTP(w, req)
	if w.Code != 401 {
		t.Fatal(w.Code)
	}
	got := timelineRead(t, root, "00:00:00", "00:00:01")
	if got.Complete || len(got.Tracks) != 0 || len(got.Gaps) != 1 {
		t.Fatal(got)
	}
}
func TestTimelineSplitOnMotionOrMiss(t *testing.T) {
	root := t.TempDir()
	timelineFixture(t, root, timelineSession, 42, "00:00:00", 4.25, 5, `{"sample":0,"label":"car","box":[0,0,0.2,0.2]},{"sample":1,"label":"car","box":[0.8,0.8,1,1]},{"sample":3,"label":"car","box":[0.8,0.8,1,1]},{"sample":4,"label":"car","box":[0.8,0.8,1,1]}`)
	got := timelineRead(t, root, "00:00:00", "00:00:04.25")
	if !got.Complete || len(got.Tracks) != 3 || got.Tracks[0].Duration != 1 || got.Tracks[1].Duration != 1 || got.Tracks[2].Duration != 1.25 {
		t.Fatal(got)
	}
}
func TestTimelineBounds(t *testing.T) {
	for _, q := range []string{"", "from=no&to=no", "from=2026-01-02T00:00:00Z&to=2026-01-02T00:00:00Z", "from=2026-01-01T00:00:00Z&to=2026-01-02T00:00:01Z"} {
		w := httptest.NewRecorder()
		serveTimeline(w, httptest.NewRequest("GET", "/timeline?"+q, nil), t.TempDir())
		if w.Code != 400 {
			t.Errorf("%q: status %d", q, w.Code)
		}
	}
}
