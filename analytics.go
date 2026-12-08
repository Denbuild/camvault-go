package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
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
	Samples int              `json:"samples"`
	Events  []analyticsEvent `json:"events"`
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

func analyticsLoop(ctx context.Context, dataDir string) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for ctx.Err() == nil {
		analyticsScan(ctx, dataDir, runAnalyticsDetector)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func runAnalyticsDetector(ctx context.Context, p string) (r analyticsReport, err error) {
	model := os.Getenv("CAMVAULT_MODEL_DIR")
	if model == "" {
		model = "/var/lib/camvault/models"
	}
	cmd := exec.CommandContext(ctx, "hermes-heavy", "--", "/usr/bin/python3", "-c", analyticsWorker, p, model)
	cmd.Stderr = os.Stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 45 * time.Second
	b, err := cmd.Output()
	if err != nil {
		return r, err
	}
	err = json.Unmarshal(b, &r)
	return r, err
}

type analyticsRunner func(context.Context, string) (analyticsReport, error)

func analyticsScan(ctx context.Context, root string, run analyticsRunner) {
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			log.Printf("analytics: %v", err)
			return nil
		}
		if d.Type().IsRegular() && filepath.Ext(p) == ".ts" {
			if err := analyzeSegment(ctx, p, run); err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("analytics %q: %v", p, err)
			}
		}
		return nil
	})
	if err != nil && ctx.Err() == nil {
		log.Printf("analytics scan: %v", err)
	}
}

func analyzeSegment(ctx context.Context, p string, run analyticsRunner) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); errors.Is(err, syscall.EWOULDBLOCK) {
		return nil
	} else if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		return err
	}
	side := strings.TrimSuffix(p, ".ts") + ".json"
	var old analyticsSidecar
	if b, e := os.ReadFile(side); e == nil {
		if json.Unmarshal(b, &old) == nil && old.Version == 1 && old.Segment == st.Name() && old.Size == st.Size() && old.Modified == st.ModTime().UnixNano() && old.Samples > 0 && old.Events != nil {
			return nil
		}
	} else if !os.IsNotExist(e) {
		return e
	}
	r, err := run(ctx, p)
	if err != nil {
		return err
	}
	if r.Samples <= 0 || r.Events == nil {
		return fmt.Errorf("invalid detector report")
	}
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
