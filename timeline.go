package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

type timelineSpan struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}
type timelineTrack struct {
	timelineSpan
	Class    string  `json:"class"`
	Duration float64 `json:"duration_seconds"`
}
type timelineResponse struct {
	From     time.Time       `json:"from"`
	To       time.Time       `json:"to"`
	Tracks   []timelineTrack `json:"tracks"`
	Complete bool            `json:"complete"`
	Gaps     []timelineSpan  `json:"gaps"`
}

func serveTimeline(w http.ResponseWriter, r *http.Request, dataDir string) {
	q := r.URL.Query()
	from, e := time.Parse(time.RFC3339Nano, q.Get("from"))
	to, f := time.Parse(time.RFC3339Nano, q.Get("to"))
	if e != nil || f != nil || len(q["from"]) != 1 || len(q["to"]) != 1 || !from.Before(to) || to.Sub(from) > 24*time.Hour {
		http.Error(w, "from and to must specify a positive RFC3339 interval of at most 24 hours", 400)
		return
	}
	out := timelineResponse{From: from.UTC(), To: to.UTC(), Tracks: []timelineTrack{}, Gaps: []timelineSpan{}}
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		http.Error(w, "archive unavailable", 500)
		return
	}
	defer root.Close()
	err = out.collect(r, root)
	if err != nil {
		http.Error(w, "archive unavailable", 500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if r.Method != "HEAD" {
		json.NewEncoder(w).Encode(out)
	}
}

func timelineList(root *os.Root, path string) ([]os.DirEntry, error) {
	f, err := root.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
}

type timelineReport struct {
	Started  time.Time           `json:"started_at"`
	Duration float64             `json:"duration_seconds"`
	Samples  int                 `json:"samples"`
	Events   []timelineDetection `json:"events"`
	Segment  string              `json:"segment"`
}

func (r timelineReport) end() time.Time {
	return r.Started.Add(time.Duration(math.Round(r.Duration * 1e9)))
}

type timelineDetection struct {
	Sample *int      `json:"sample"`
	Label  string    `json:"label"`
	Box    []float64 `json:"box"`
}

func readTimelineReport(root *os.Root, dir string, file timelineFile) *timelineReport {
	f, err := root.Open(filepath.Join(dir, file.name))
	if err != nil {
		return nil
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > 8<<20 {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(f, (8<<20)+1))
	var r timelineReport
	if err != nil || len(b) > 8<<20 || json.Unmarshal(b, &r) != nil || r.Started.IsZero() || r.Segment != strings.TrimSuffix(file.name, ".json")+".ts" || r.Duration <= 0 || r.Duration > 86400 || r.Samples <= 0 || r.Samples > 86400 || r.Events == nil {
		return nil
	}
	r.Started = r.Started.UTC()
	counts := map[int]int{}
	for _, d := range r.Events {
		b := d.Box
		if d.Sample == nil || *d.Sample < 0 || *d.Sample >= r.Samples || len(b) != 4 || (d.Label != "person" && d.Label != "car") || b[0] < 0 || b[1] < 0 || b[2] > 1 || b[3] > 1 || b[2] <= b[0] || b[3] <= b[1] {
			return nil
		}
		counts[*d.Sample]++
		if counts[*d.Sample] > 256 {
			return nil
		}
	}
	return &r
}

type timelineFile struct {
	name string
	seq  uint64
}

// Discard media names per batch; even a long-running session needs no media I/O.
func timelineFiles(ctx context.Context, root *os.Root, dir string) ([]timelineFile, error) {
	f, err := root.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var files []timelineFile
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entries, err := f.ReadDir(256)
		for _, e := range entries {
			stem, ok := strings.CutSuffix(e.Name(), ".json")
			if !ok || !e.Type().IsRegular() || !segmentName.MatchString(stem+".ts") {
				continue
			}
			n, err := strconv.ParseUint(stem, 10, 64)
			if err == nil {
				files = append(files, timelineFile{e.Name(), n})
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].seq < files[j].seq })
	return files, nil
}

func (out *timelineResponse) collect(req *http.Request, root *os.Root) error {
	entries, err := timelineList(root, "archive")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	type session struct {
		name  string
		start time.Time
	}
	var sessions []session
	for _, e := range entries {
		if !e.IsDir() || !sessionName.MatchString(e.Name()) {
			continue
		}
		t, err := time.Parse("20060102T150405Z", e.Name()[:16])
		if err == nil && t.Before(out.To) {
			sessions = append(sessions, session{e.Name(), t})
		}
	}
	sort.Slice(sessions, func(i, j int) bool { return sessions[i].name < sessions[j].name })
	var covered []timelineSpan
	first := sort.Search(len(sessions), func(i int) bool { return sessions[i].start.After(out.From) })
	if first > 0 {
		predecessor := sessions[first-1].start
		for first > 0 && sessions[first-1].start.Equal(predecessor) {
			first--
		}
	}
	for _, s := range sessions[first:] {
		if err := req.Context().Err(); err != nil {
			return err
		}
		dir := filepath.Join("archive", s.name)
		files, err := timelineFiles(req.Context(), root, dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		read := func(i int) *timelineReport { return readTimelineReport(root, dir, files[i]) }
		// Segment basenames are ordered sequence numbers, not timestamps. Probe actual report times.
		lo, hi := 0, len(files)
		for lo < hi {
			mid := lo + (hi-lo)/2
			r := read(mid)
			if r == nil {
				break
			}
			if !r.end().After(out.From) {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		var active []timelineActive
		var prevEnd time.Time
		var prevSeq uint64
		for j := lo; j < len(files); j++ {
			if err := req.Context().Err(); err != nil {
				return err
			}
			r := read(j)
			if r == nil {
				active = nil
				continue
			}
			if !r.Started.Before(out.To) {
				break
			}
			if !r.end().After(out.From) {
				continue
			}
			if prevSeq+1 != files[j].seq || r.Started.Sub(prevEnd).Abs() > 100*time.Millisecond {
				active = nil
			}
			prevSeq = files[j].seq
			prevEnd = r.end()
			samples := map[int][]analyticsEvent{}
			for _, e := range r.Events {
				samples[*e.Sample] = append(samples[*e.Sample], analyticsEvent{Label: e.Label, Box: [4]float64(e.Box)})
			}
			for n := 0; n < r.Samples; n++ {
				start := r.Started.Add(time.Duration(n) * time.Second)
				end := earlier(start.Add(time.Second), r.end())
				span := timelineSpan{later(start, out.From), earlier(end, out.To)}
				if !span.Start.Before(span.End) {
					continue
				}
				if len(covered) > 0 && covered[len(covered)-1].End.Equal(span.Start) {
					covered[len(covered)-1].End = span.End
				} else {
					covered = append(covered, span)
				}
				active = out.match(active, samples[n], span)
			}
			if r.Started.Add(time.Duration(r.Samples) * time.Second).Before(prevEnd) {
				active = nil
			}
		}
	}
	sort.Slice(covered, func(i, j int) bool { return covered[i].Start.Before(covered[j].Start) })
	t := out.From
	for _, s := range covered {
		if t.Before(s.Start) {
			out.Gaps = append(out.Gaps, timelineSpan{t, s.Start})
		}
		t = later(t, s.End)
	}
	if t.Before(out.To) {
		out.Gaps = append(out.Gaps, timelineSpan{t, out.To})
	}
	out.Complete = len(out.Gaps) == 0
	sort.SliceStable(out.Tracks, func(i, j int) bool { return out.Tracks[i].Start.Before(out.Tracks[j].Start) })
	return nil
}
func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

type timelineActive struct {
	index int
	box   [4]float64
}

func timelineOverlap(a, b [4]float64) float64 {
	w := max(0, min(a[2], b[2])-max(a[0], b[0]))
	h := max(0, min(a[3], b[3])-max(a[1], b[1]))
	i := w * h
	return i / ((a[2]-a[0])*(a[3]-a[1]) + (b[2]-b[0])*(b[3]-b[1]) - i)
}
func (out *timelineResponse) match(prev []timelineActive, ds []analyticsEvent, span timelineSpan) []timelineActive {
	type pair struct {
		i, j  int
		score float64
	}
	var pairs []pair
	for i, a := range prev {
		for j, d := range ds {
			if out.Tracks[a.index].Class == d.Label {
				if score := timelineOverlap(a.box, d.Box); score >= 0.3 {
					pairs = append(pairs, pair{i, j, score})
				}
			}
		}
	}
	sort.SliceStable(pairs, func(i, j int) bool { return pairs[i].score > pairs[j].score })
	used := make([]bool, len(prev))
	next := make([]timelineActive, len(ds))
	for i := range next {
		next[i].index = -1
	}
	for _, p := range pairs {
		if used[p.i] || next[p.j].index >= 0 {
			continue
		}
		used[p.i] = true
		next[p.j].index = prev[p.i].index
	}
	for j, d := range ds {
		a := &next[j]
		if a.index < 0 {
			a.index = len(out.Tracks)
			out.Tracks = append(out.Tracks, timelineTrack{timelineSpan: timelineSpan{span.Start, span.Start}, Class: d.Label})
		}
		tr := &out.Tracks[a.index]
		if span.End.After(tr.End) {
			tr.Duration += span.End.Sub(later(span.Start, tr.End)).Seconds()
			tr.End = span.End
		}
		a.box = d.Box
	}
	return next
}
