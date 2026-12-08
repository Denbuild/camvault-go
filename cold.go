package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type coldConfig struct{ height, fps, kbps int }

func defaultCold() coldConfig { return coldConfig{720, 8, 180} }

func coldCommand(ctx context.Context, exe string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "hermes-heavy", append([]string{"--", "/usr/bin/" + exe}, args...)...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 45 * time.Second
	return cmd
}

type coldStream struct {
	Codec         string `json:"codec_name"`
	Width, Height int
	Duration      string
	Frames        string `json:"nb_frames"`
}

func probeCold(ctx context.Context, p, format string) (coldStream, float64, error) {
	// Header inspection only; all decoding and encoding goes through the heavy runner.
	cmd := exec.CommandContext(ctx, "/usr/bin/ffprobe", "-v", "error", "-protocol_whitelist", "file", "-f", format, "-select_streams", "v:0", "-show_entries", "stream=codec_name,width,height,duration,nb_frames", "-of", "json", p)
	b, e := cmd.Output()
	var r struct{ Streams []coldStream }
	if e != nil {
		return coldStream{}, 0, e
	}
	if e = json.Unmarshal(b, &r); e != nil || len(r.Streams) != 1 {
		return coldStream{}, 0, errors.New("invalid video stream")
	}
	s := r.Streams[0]
	duration, e := strconv.ParseFloat(s.Duration, 64)
	if e != nil || !(duration > 0) || math.IsInf(duration, 0) || s.Width < 2 || s.Height < 2 {
		return s, 0, errors.New("invalid video duration or dimensions")
	}
	return s, duration, nil
}

// Originals and reports stay in archive/<session>/<sequence>.{ts,json}; only the
// media extension changes after publication. Never trust a pre-existing MP4:
// regenerate it from this locked TS, including after a crash between rename/unlink.
func compressCold(ctx context.Context, p string, now time.Time, c coldConfig) error {
	if !segmentName.MatchString(filepath.Base(p)) {
		return nil
	}
	// This path may have been indexed almost an hour ago; do not follow a
	// replaced session/archive symlink into an unrelated tree.
	for _, dir := range []string{filepath.Dir(p), filepath.Dir(filepath.Dir(p))} {
		st, e := os.Lstat(dir)
		if e != nil {
			return e
		}
		if !st.IsDir() {
			return errors.New("invalid archive directory")
		}
	}
	src, e := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if e != nil {
		return e
	}
	defer src.Close()
	if e = syscall.Flock(int(src.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		return e
	}
	st, e := src.Stat()
	if e != nil {
		return e
	}
	if !st.Mode().IsRegular() || !st.ModTime().Before(now.Add(-time.Hour)) {
		return nil
	}
	base := strings.TrimSuffix(p, ".ts")
	side := base + ".json"
	if !coldApproved(side, st) {
		return nil
	}
	// Even an old finalized segment may still be in the live playlist after a camera outage.
	dir := filepath.Dir(p)
	playlist, e := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(dir)), "live.m3u8"))
	if e != nil && !os.IsNotExist(e) {
		return e
	}
	uri := "/archive/" + filepath.Base(dir) + "/" + st.Name()
	for _, line := range strings.Split(string(playlist), "\n") {
		if strings.TrimSpace(line) == uri {
			return nil
		}
	}
	stream, duration, e := probeCold(ctx, p, "mpegts")
	if e != nil {
		return e
	}
	tmp, e := os.CreateTemp(dir, ".cold-*.tmp")
	if e != nil {
		return e
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	// Cap rate relative to the raw bytes as well as the configured ceiling. Very
	// short/cheap streams need a constant-quality fallback below the bitrate floor.
	rate := min(c.kbps, max(1, int(float64(st.Size())*0.006/duration)))
	fps := c.fps
	h := c.height
	var final os.FileInfo
	for attempt := 0; attempt < 3; attempt++ {
		width := max(2, h*16/9)
		filter := fmt.Sprintf("setpts=PTS-STARTPTS,fps=%d:round=near,scale=w='min(iw,%d)':h='min(ih,%d)':force_original_aspect_ratio=decrease:force_divisible_by=2", fps, width, h)
		args := []string{"-nostdin", "-v", "error", "-xerror", "-y", "-threads", "1", "-protocol_whitelist", "file", "-f", "mpegts", "-i", p, "-map", "0:v:0", "-an", "-filter_threads", "1", "-vf", filter, "-c:v", "libx264", "-threads", "1", "-pix_fmt", "yuv420p", "-preset", "veryfast"}
		if attempt == 0 {
			args = append(args, "-b:v", fmt.Sprintf("%dk", rate), "-maxrate", fmt.Sprintf("%dk", rate), "-bufsize", fmt.Sprintf("%dk", 2*rate))
		} else {
			args = append(args, "-crf", strconv.Itoa(34+5*attempt))
		}
		args = append(args, "-movflags", "+faststart", "-f", "mp4", tmp.Name())
		if e = coldCommand(ctx, "ffmpeg", args...).Run(); e != nil {
			return fmt.Errorf("encode: %w", e)
		}
		final, e = tmp.Stat()
		if e != nil {
			return e
		}
		if final.Size() < st.Size() {
			break
		}
		if attempt == 2 {
			return errors.New("cold output is not smaller")
		}
		h = max(2, min(h, stream.Height)/2)
		fps = max(1, fps/2)
	}
	out, d, e := probeCold(ctx, tmp.Name(), "mov")
	if e != nil {
		return e
	}
	frames, _ := strconv.Atoi(out.Frames)
	if frames < 1 || out.Codec != "h264" || out.Width > stream.Width || out.Height > stream.Height || out.Width > h*16/9 || out.Height > h || math.Abs(d-duration) > math.Min(duration*0.12, 1/float64(fps)+0.05) {
		return errors.New("cold video validation failed")
	}
	if e = coldCommand(ctx, "ffmpeg", "-nostdin", "-v", "error", "-xerror", "-threads", "1", "-protocol_whitelist", "file", "-f", "mov", "-i", tmp.Name(), "-map", "0:v:0", "-f", "null", "-").Run(); e != nil {
		return fmt.Errorf("cold decode: %w", e)
	}
	if e = os.Chtimes(tmp.Name(), st.ModTime(), st.ModTime()); e != nil {
		return e
	}
	if e = tmp.Sync(); e != nil {
		return e
	}
	df, e := os.Open(dir)
	if e != nil {
		return e
	}
	defer df.Close()
	current, e := os.Lstat(p)
	if e != nil {
		return e
	}
	if !os.SameFile(st, current) || st.Size() != current.Size() || !st.ModTime().Equal(current.ModTime()) || !coldApproved(side, current, duration) {
		return errors.New("source or report changed")
	}
	if e = ctx.Err(); e != nil {
		return e
	}
	if e = os.Rename(tmp.Name(), base+".mp4"); e != nil {
		return e
	}
	if e = df.Sync(); e != nil {
		return e
	}
	if e = os.Remove(p); e != nil {
		return e
	}
	return df.Sync()
}
func coldApproved(path string, st os.FileInfo, duration ...float64) bool {
	info, e := os.Lstat(path)
	if e != nil || !info.Mode().IsRegular() || info.Size() > 16<<20 {
		return false
	}
	b, e := os.ReadFile(path)
	var r struct {
		analyticsSidecar
		Error string `json:"error"`
	}
	if e != nil || json.Unmarshal(b, &r) != nil || r.Error != "" || r.StartedAt.IsZero() || !(r.DurationSeconds > 0) || r.Version != 1 || r.Segment != st.Name() || r.Modified != st.ModTime().UnixNano() || r.Size != st.Size() || r.Samples <= 0 || r.Events == nil {
		return false
	}
	if len(duration) > 0 && math.Abs(r.DurationSeconds-duration[0]) > 0.15 {
		return false
	}
	for _, v := range r.Events {
		if v.Sample < 0 || v.Sample >= r.Samples || (v.Label != "person" && v.Label != "car") || v.Confidence < 0.5 || v.Confidence > 1 || v.Box[0] < 0 || v.Box[1] < 0 || v.Box[2] > 1 || v.Box[3] > 1 || v.Box[0] >= v.Box[2] || v.Box[1] >= v.Box[3] {
			return false
		}
	}
	return true
}
func coldSettings() (coldConfig, error) {
	c := defaultCold()
	for _, opt := range []struct {
		name   string
		val    *int
		lo, hi int
	}{{"CAMVAULT_COLD_HEIGHT", &c.height, 2, 720}, {"CAMVAULT_COLD_FPS", &c.fps, 1, 30}, {"CAMVAULT_COLD_KBPS", &c.kbps, 1, 4000}} {
		if s, ok := os.LookupEnv(opt.name); ok {
			n, e := strconv.Atoi(s)
			if e != nil || n < opt.lo || n > opt.hi {
				return c, fmt.Errorf("%s must be between %d and %d", opt.name, opt.lo, opt.hi)
			}
			*opt.val = n
		}
	}
	return c, nil
}

// The existing hourly retention walk also rebuilds the in-memory raw index.
// A newly finalized TS is therefore discovered before (or just as) it ages in.
// The minute timer examines only raw candidates. Pruning and replacement share
// one worker; analytics uses the same exclusive file lock as compressCold.
func coldLoop(ctx context.Context, root string, c coldConfig) {
	var hot map[string]time.Time
	var rebuild time.Time
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		now := time.Now()
		if !now.Before(rebuild) {
			hot = make(map[string]time.Time)
			if e := pruneIndexed(root, now, hot); e != nil {
				log.Printf("retention/index: %v", e)
			}
			rebuild = now.Add(time.Hour)
		}
		processHot(ctx, hot, now, c, rebuild)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
func processHot(ctx context.Context, hot map[string]time.Time, now time.Time, c coldConfig, until ...time.Time) {
	for p, mtime := range hot {
		if ctx.Err() != nil || len(until) > 0 && !time.Now().Before(until[0]) {
			return
		}
		if !mtime.Before(now.Add(-time.Hour)) {
			continue
		}
		e := compressCold(ctx, p, now, c)
		if _, err := os.Lstat(p); errors.Is(err, os.ErrNotExist) {
			delete(hot, p)
		} else if e != nil && ctx.Err() == nil && !errors.Is(e, syscall.EWOULDBLOCK) {
			log.Printf("cold %q: %v", p, e)
		}
	}
}

var coldTempName = regexp.MustCompile(`^\.cold-[0-9]+\.tmp$`)

// Expiring a raw recording and its report must not race publication by analytics.
// A report's lifetime follows its media, not the timestamp of a backfill.
func expireArchiveFile(p string) error {
	ext := filepath.Ext(p)
	base := strings.TrimSuffix(p, ext)
	if ext == ".json" {
		for _, media := range []string{".ts", ".mp4"} {
			if _, e := os.Lstat(base + media); e == nil {
				return nil
			} else if !os.IsNotExist(e) {
				return e
			}
		}
	}
	if ext == ".ts" {
		f, e := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if os.IsNotExist(e) {
			return nil
		}
		if e != nil {
			return e
		}
		defer f.Close()
		if e = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); errors.Is(e, syscall.EWOULDBLOCK) {
			return nil
		} else if e != nil {
			return e
		}
	}
	if e := os.Remove(p); e != nil && !os.IsNotExist(e) {
		return e
	}
	if ext == ".ts" || ext == ".mp4" {
		return expireArchiveFile(base + ".json")
	}
	return nil
}
