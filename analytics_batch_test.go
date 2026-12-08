package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHalfHourCadence(t *testing.T) {
	if analyticsInterval != 30*time.Minute {
		t.Fatalf("interval %s", analyticsInterval)
	}
}
func TestBatchReconcilesPendingAndKeepsPartialSuccess(t *testing.T) {
	root := t.TempDir()
	dir := testArchive(t, root)
	put := func(p, s string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 35; i++ {
		put(filepath.Join(dir, fmt.Sprintf("%09d.ts", i)), "ts")
	}
	put(filepath.Join(dir, "000000040.ts.tmp"), "writing")
	put(filepath.Join(root, "000000039.ts"), "not archive")
	put(filepath.Join(dir, "historic.mp4"), "cold")
	put(filepath.Join(root, "live.m3u8"), "#EXTM3U\n#EXT-X-PROGRAM-DATE-TIME:2026-01-02T03:04:05.123+01:00\n#EXTINF:4.2,\n/archive/"+testSession+"/000000000.ts\n")
	end := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	file := filepath.Join(dir, "000000001.ts")
	if err := os.Chtimes(file, end, end); err != nil {
		t.Fatal(err)
	}
	var calls, saw int
	err := analyticsScan(context.Background(), root, func(ctx context.Context, paths []string) ([]analyticsResult, error) {
		calls++
		saw += len(paths)
		if len(paths) > analyticsBatchSize {
			t.Fatal("oversized batch")
		}
		var out []analyticsResult
		for _, p := range paths {
			v := analyticsResult{Path: p, Report: analyticsReport{DurationSeconds: 4.125, Samples: 5, Events: []analyticsEvent{}}}
			if strings.HasSuffix(p, "034.ts") {
				v.Error = "decode failed"
			}
			out = append(out, v)
		}
		return out, nil
	})
	if err == nil || saw != 35 || calls >= 35 || calls < 2 {
		t.Fatalf("err=%v saw=%d calls=%d", err, saw, calls)
	}
	for i, want := range []time.Time{time.Date(2026, 1, 2, 2, 4, 5, 123000000, time.UTC), end.Add(-4125 * time.Millisecond)} {
		var r analyticsSidecar
		b, e := os.ReadFile(filepath.Join(dir, fmt.Sprintf("%09d.json", i)))
		if e != nil {
			t.Fatal(e)
		}
		if e = json.Unmarshal(b, &r); e != nil || r.StartedAt != want || r.DurationSeconds != 4.125 {
			t.Fatalf("bad sidecar %s: %v", b, e)
		}
	}
	if _, e := os.Stat(filepath.Join(dir, "000000034.json")); !os.IsNotExist(e) {
		t.Fatal("failed file marked done")
	}
}
func TestGuardedDetectorBatch(t *testing.T) {
	p := os.Getenv("CAMVAULT_TEST_TS")
	if p == "" {
		t.Skip("requires person/car TS fixture and installed weights")
	}
	bad := filepath.Join(t.TempDir(), "bad.ts")
	if err := os.WriteFile(bad, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := runAnalyticsDetector(context.Background(), []string{p, bad, p})
	if err == nil || len(out) != 3 || out[1].Error == "" {
		t.Fatalf("batch failure not isolated: results=%d err=%v", len(out), err)
	}
	for _, i := range []int{0, 2} {
		r := out[i].Report
		if r.DurationSeconds <= 0 || r.Samples <= 0 {
			t.Fatal(r)
		}
		labels := map[int]map[string]bool{}
		for _, e := range r.Events {
			if labels[e.Sample] == nil {
				labels[e.Sample] = map[string]bool{}
			}
			labels[e.Sample][e.Label] = true
		}
		for s := 0; s < r.Samples; s++ {
			if !labels[s]["person"] || !labels[s]["car"] {
				t.Fatalf("missing simultaneous detections in second %d: %v", s, labels[s])
			}
		}
		t.Logf("clip %d: duration %.6fs samples %d events %d", i, r.DurationSeconds, r.Samples, len(r.Events))
	}
}
func TestAnalyticsRejectsSymlinkArchive(t *testing.T) {
	real := t.TempDir()
	dir := testArchive(t, real)
	if e := os.WriteFile(filepath.Join(dir, "000000001.ts"), []byte("video"), 0600); e != nil {
		t.Fatal(e)
	}
	root := t.TempDir()
	if e := os.Symlink(filepath.Join(real, "archive"), filepath.Join(root, "archive")); e != nil {
		t.Fatal(e)
	}
	analyticsScan(context.Background(), root, func(context.Context, []string) ([]analyticsResult, error) {
		t.Fatal("followed symlink")
		return nil, nil
	})
}
