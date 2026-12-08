package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type analyticsEvent struct {
	Sample     int        `json:"sample"`
	Label      string     `json:"label"`
	Confidence float64    `json:"confidence"`
	Box        [4]float64 `json:"box"`
}
type analyticsReport struct {
	StartedAt       time.Time        `json:"started_at"`
	DurationSeconds float64          `json:"duration_seconds"`
	Samples         int              `json:"samples"`
	Events          []analyticsEvent `json:"events"`
}
type analyticsSidecar struct {
	Version  int    `json:"version"`
	Segment  string `json:"segment"`
	Size     int64  `json:"size_bytes"`
	Modified int64  `json:"mtime_ns"`
	analyticsReport
}

//go:embed detector.py
var analyticsWorker string

const analyticsInterval = 30 * time.Minute

func analyticsLoop(ctx context.Context, dataDir string) {
	ticker := time.NewTicker(analyticsInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := analyticsScan(ctx, dataDir, runAnalyticsDetector); err != nil && ctx.Err() == nil {
			log.Printf("analytics: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

const analyticsBatchSize = 32

type analyticsResult struct {
	Path   string          `json:"path"`
	Report analyticsReport `json:"report"`
	Error  string          `json:"error"`
}
type analyticsRunner func(context.Context, []string) ([]analyticsResult, error)

func runAnalyticsDetector(ctx context.Context, paths []string) ([]analyticsResult, error) {
	model := os.Getenv("CAMVAULT_MODEL_DIR")
	if model == "" {
		model = "/var/lib/camvault/models"
	}
	args := append([]string{"--", "/usr/bin/python3", "-c", analyticsWorker, model}, paths...)
	cmd := exec.CommandContext(ctx, "hermes-heavy", args...)
	cmd.Stderr = os.Stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 45 * time.Second
	b, runErr := cmd.Output()
	dec := json.NewDecoder(bytes.NewReader(b))
	var out []analyticsResult
	for {
		var v analyticsResult
		err := dec.Decode(&v)
		if errors.Is(err, io.EOF) {
			return out, runErr
		}
		if err != nil {
			return out, errors.Join(runErr, err)
		}
		out = append(out, v)
	}
}

// Only the recorder's own playlist paths are matched, never opened as inputs.
func playlistStarts(root string) (map[string]time.Time, error) {
	starts := map[string]time.Time{}
	b, e := os.ReadFile(filepath.Join(root, "live.m3u8"))
	if os.IsNotExist(e) {
		return starts, nil
	}
	if e != nil {
		return nil, e
	}
	var at time.Time
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if stamp, ok := strings.CutPrefix(line, "#EXT-X-PROGRAM-DATE-TIME:"); ok {
			at, e = time.Parse(time.RFC3339Nano, stamp)
			if e != nil {
				at, e = time.Parse("2006-01-02T15:04:05-0700", stamp)
			}
			if e != nil {
				return starts, e
			}
		} else if line != "" && !strings.HasPrefix(line, "#") {
			if !at.IsZero() && strings.HasPrefix(line, "/archive/") {
				starts[filepath.Join(root, line)] = at.UTC()
			}
			at = time.Time{}
		}
	}
	return starts, nil
}

// Read one page at a time: an uninterrupted session can contain months of files.
func analyticsEntries(ctx context.Context, dir string, visit func(fs.DirEntry)) error {
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		entries, err := f.ReadDir(256)
		for _, entry := range entries {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			visit(entry)
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

type pendingAnalytics struct {
	file *os.File
	info os.FileInfo
}

func analyticsScan(ctx context.Context, root string, run analyticsRunner) error {
	starts, first := playlistStarts(root)
	note := func(err error) {
		if err != nil && first == nil {
			first = err
		}
	}
	var batch []pendingAnalytics
	flush := func() {
		if len(batch) == 0 {
			return
		}
		paths := make([]string, len(batch))
		for i, v := range batch {
			paths[i] = v.file.Name()
		}
		results, err := run(ctx, paths)
		note(err)
		for i, v := range batch {
			p := paths[i]
			switch {
			case i >= len(results) || results[i].Path != p:
				note(fmt.Errorf("missing or mismatched result for %q", p))
			case results[i].Error != "":
				note(fmt.Errorf("%q: %s", p, results[i].Error))
			default:
				r := results[i].Report
				r.StartedAt = starts[p]
				if r.StartedAt.IsZero() { // Approximation: recorder write completion is not the camera's media clock.
					r.StartedAt = v.info.ModTime().UTC().Add(-time.Duration(math.Round(r.DurationSeconds * float64(time.Second))))
				}
				note(publishAnalytics(ctx, p, v.info, r))
			}
			v.file.Close()
		}
		batch = nil
	}
	archive := filepath.Join(root, "archive")
	err := analyticsEntries(ctx, archive, func(entry fs.DirEntry) {
		if !entry.IsDir() || !sessionName.MatchString(entry.Name()) {
			return
		}
		dir := filepath.Join(archive, entry.Name())
		note(analyticsEntries(ctx, dir, func(d fs.DirEntry) {
			if !d.Type().IsRegular() || !segmentName.MatchString(d.Name()) {
				return
			}
			job, err := pendingSegment(filepath.Join(dir, d.Name()))
			note(err)
			if job.file != nil {
				batch = append(batch, job)
				if len(batch) == analyticsBatchSize {
					flush()
				}
			}
		}))
	})
	note(err)
	if ctx.Err() != nil {
		for _, v := range batch {
			v.file.Close()
		}
		return ctx.Err()
	}
	flush()
	return first
}

func pendingSegment(p string) (job pendingAnalytics, err error) {
	f, err := os.Open(p)
	if err != nil {
		return job, err
	}
	defer func() {
		if job.file == nil {
			f.Close()
		}
	}()
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); errors.Is(err, syscall.EWOULDBLOCK) {
		return job, nil
	} else if err != nil {
		return job, err
	}
	st, err := f.Stat()
	if err != nil {
		return job, err
	}
	var old analyticsSidecar
	b, e := os.ReadFile(strings.TrimSuffix(p, ".ts") + ".json")
	if e == nil {
		if json.Unmarshal(b, &old) == nil && old.Version == 1 && old.Segment == st.Name() && old.Size == st.Size() && old.Modified == st.ModTime().UnixNano() && old.Samples > 0 && old.Events != nil && !old.StartedAt.IsZero() && old.DurationSeconds > 0 {
			return job, nil
		}
	} else if !os.IsNotExist(e) {
		return job, e
	}
	return pendingAnalytics{f, st}, nil
}

func publishAnalytics(ctx context.Context, p string, st os.FileInfo, r analyticsReport) error {
	if r.Samples <= 0 || r.Events == nil || !(r.DurationSeconds > 0) || math.IsInf(r.DurationSeconds, 0) {
		return fmt.Errorf("invalid detector report for %q", p)
	}
	side := strings.TrimSuffix(p, ".ts") + ".json"
	dir := filepath.Dir(p)
	tmp, err := os.CreateTemp(dir, ".analytics-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	err = json.NewEncoder(tmp).Encode(analyticsSidecar{1, st.Name(), st.Size(), st.ModTime().UnixNano(), r})
	if err == nil {
		err = tmp.Sync()
	}
	ce := tmp.Close()
	if err != nil {
		return err
	}
	if ce != nil {
		return ce
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	now, err := os.Stat(p)
	if err != nil {
		return err
	}
	if !os.SameFile(st, now) || now.Size() != st.Size() || now.ModTime() != st.ModTime() {
		return fmt.Errorf("segment changed during analysis")
	}
	if err = os.Rename(tmp.Name(), side); err != nil {
		return err
	}
	df, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer df.Close()
	return df.Sync()
}
