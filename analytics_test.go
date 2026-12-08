package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const testSession = "20261208T010203Z-7"

func testArchive(t *testing.T, root string) string {
	t.Helper()
	d := filepath.Join(root, "archive", testSession)
	if err := os.MkdirAll(d, 0700); err != nil {
		t.Fatal(err)
	}
	return d
}
func eachAnalytics(run func(context.Context, string) (analyticsReport, error)) analyticsRunner {
	return func(ctx context.Context, paths []string) ([]analyticsResult, error) {
		var results []analyticsResult
		for _, p := range paths {
			r, e := run(ctx, p)
			if e != nil {
				return results, e
			}
			results = append(results, analyticsResult{Path: p, Report: r})
		}
		return results, nil
	}
}
func TestAnalyticsPositive(t *testing.T) {
	fixture := os.Getenv("CAMVAULT_TEST_TS")
	if fixture == "" {
		t.Skip("set CAMVAULT_TEST_TS to a known person clip")
	}
	b, e := os.ReadFile(fixture)
	if e != nil {
		t.Fatal(e)
	}
	root := t.TempDir()
	dir := testArchive(t, root)
	if e = os.WriteFile(filepath.Join(dir, "000000001.ts"), b, 0600); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { analyticsLoop(ctx, root); close(done) }()
	for ctx.Err() == nil {
		b, e = os.ReadFile(filepath.Join(dir, "000000001.json"))
		if e == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	<-done
	var r analyticsSidecar
	if e != nil {
		t.Fatal(e)
	}
	if e = json.Unmarshal(b, &r); e != nil {
		t.Fatal(e)
	}
	for _, label := range []string{"person", "car"} {
		found := false
		for _, v := range r.Events {
			if v.Label == label && v.Confidence >= 0.5 && v.Box[2] > v.Box[0] && v.Box[3] > v.Box[1] {
				t.Logf("detected %s %.3f; samples=%d", label, v.Confidence, r.Samples)
				found = true
				break
			}
		}
		if !found {
			t.Errorf("no %s in %+v", label, r)
		}
	}
}

func TestAnalyticsConcurrentScansPublishOnce(t *testing.T) {
	root := t.TempDir()
	dir := testArchive(t, root)
	p := filepath.Join(dir, "000000001.ts")
	if err := os.WriteFile(p, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		analyticsScan(context.Background(), root, eachAnalytics(func(context.Context, string) (analyticsReport, error) {
			close(started)
			<-release
			return analyticsReport{Samples: 1, Events: []analyticsEvent{}, DurationSeconds: 1}, nil
		}))
	}()
	<-started
	analyticsScan(context.Background(), root, eachAnalytics(func(context.Context, string) (analyticsReport, error) {
		t.Error("duplicate inference")
		return analyticsReport{}, errors.New("duplicate")
	}))
	if _, err := os.Stat(filepath.Join(dir, "000000001.json")); !os.IsNotExist(err) {
		t.Error("in-progress result visible")
	}
	close(release)
	<-done
	if _, err := os.Stat(filepath.Join(dir, "000000001.json")); err != nil {
		t.Fatal(err)
	}
}

func TestAnalyticsRetriesThenSkipsCompleted(t *testing.T) {
	root := t.TempDir()
	dir := testArchive(t, root)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	seg := filepath.Join(dir, "000000001.ts")
	for _, p := range []string{seg, seg + ".part"} {
		if err := os.WriteFile(p, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	run := func(ctx context.Context, p string) (analyticsReport, error) {
		calls++
		if p != seg {
			t.Fatalf("unexpected input %s", p)
		}
		if calls == 1 {
			return analyticsReport{}, errors.New("offline")
		}
		return analyticsReport{DurationSeconds: 1, Samples: 1, Events: []analyticsEvent{}}, nil
	}
	side := filepath.Join(dir, "000000001.json")
	analyticsScan(context.Background(), root, eachAnalytics(run))
	if _, err := os.Stat(side); !os.IsNotExist(err) {
		t.Fatal("failed run published result")
	}
	analyticsScan(context.Background(), root, eachAnalytics(run))
	analyticsScan(context.Background(), root, eachAnalytics(run))
	if calls != 2 {
		t.Fatalf("calls=%d", calls)
	}
	if _, err := os.Stat(side); err != nil {
		t.Fatal(err)
	}
}
