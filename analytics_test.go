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

func TestAnalyticsPositive(t *testing.T) {
	fixture := os.Getenv("CAMVAULT_TEST_TS")
	if fixture == "" {
		t.Skip("set CAMVAULT_TEST_TS to a known person clip")
	}
	b, e := os.ReadFile(fixture)
	if e != nil {
		t.Fatal(e)
	}
	dir := t.TempDir()
	if e = os.WriteFile(filepath.Join(dir, "positive.ts"), b, 0600); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { analyticsLoop(ctx, dir); close(done) }()
	for ctx.Err() == nil {
		b, e = os.ReadFile(filepath.Join(dir, "positive.json"))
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
	dir := t.TempDir()
	p := filepath.Join(dir, "a.ts")
	if err := os.WriteFile(p, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		analyticsScan(context.Background(), dir, func(context.Context, string) (analyticsReport, error) {
			close(started)
			<-release
			return analyticsReport{1, []analyticsEvent{}}, nil
		})
	}()
	<-started
	analyticsScan(context.Background(), dir, func(context.Context, string) (analyticsReport, error) {
		t.Error("duplicate inference")
		return analyticsReport{}, errors.New("duplicate")
	})
	if _, err := os.Stat(filepath.Join(dir, "a.json")); !os.IsNotExist(err) {
		t.Error("in-progress result visible")
	}
	close(release)
	<-done
	if _, err := os.Stat(filepath.Join(dir, "a.json")); err != nil {
		t.Fatal(err)
	}
}

func TestAnalyticsRetriesThenSkipsCompleted(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "camera", "date")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	seg := filepath.Join(dir, "a.ts")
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
		return analyticsReport{Samples: 1, Events: []analyticsEvent{}}, nil
	}
	side := filepath.Join(dir, "a.json")
	analyticsScan(context.Background(), root, run)
	if _, err := os.Stat(side); !os.IsNotExist(err) {
		t.Fatal("failed run published result")
	}
	analyticsScan(context.Background(), root, run)
	analyticsScan(context.Background(), root, run)
	if calls != 2 {
		t.Fatalf("calls=%d", calls)
	}
	if _, err := os.Stat(side); err != nil {
		t.Fatal(err)
	}
}
