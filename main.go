package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

var sessionName = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[0-9]+$`)
var archiveMediaName = regexp.MustCompile(`^[0-9]{9,}\.(ts|mp4)$`)
var segmentName = regexp.MustCompile(`^[0-9]{9,}\.ts$`)

func newHandler(dataDir, password string) http.Handler {
	expected := sha256.Sum256([]byte(password))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		user, pass, ok := r.BasicAuth()
		actual := sha256.Sum256([]byte(pass))
		if !ok || password == "" || user != "camera" || subtle.ConstantTimeCompare(expected[:], actual[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="camvault"`)
			http.Error(w, "authentication required", 401)
			return
		}
		if r.Method != "GET" && r.Method != "HEAD" {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "read only", 405)
			return
		}
		var name, mime string
		var listing *regexp.Regexp
		parts := strings.Split(r.URL.Path, "/")
		switch {
		case len(parts) == 4 && parts[1] == "events" && sessionName.MatchString(parts[2]) && strings.HasSuffix(parts[3], ".json") && segmentName.MatchString(strings.TrimSuffix(parts[3], ".json")+".ts"):
			name = "archive/" + parts[2] + "/" + parts[3]
			mime = "application/json"
		case r.URL.Path == "/timeline":
			serveTimeline(w, r, dataDir)
			return
		case r.URL.Path == "/live.m3u8":
			name = "live.m3u8"
			mime = "application/vnd.apple.mpegurl"
		case r.URL.Path == "/archive/":
			name = "archive"
			listing = sessionName
		case len(parts) == 4 && parts[1] == "archive" && sessionName.MatchString(parts[2]) && (parts[3] == "" || archiveMediaName.MatchString(parts[3])):
			name = "archive/" + parts[2]
			if parts[3] == "" {
				listing = archiveMediaName
			} else {
				name += "/" + parts[3]
				mime = "video/mp2t"
				if strings.HasSuffix(name, ".mp4") {
					mime = "video/mp4"
				}
			}
		default:
			http.NotFound(w, r)
			return
		}
		f, err := os.OpenInRoot(dataDir, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if listing != nil && st.IsDir() {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == "HEAD" {
				return
			}
			io.WriteString(w, "[")
			sep := ""
			for {
				entries, err := f.ReadDir(256)
				for _, entry := range entries {
					if listing.MatchString(entry.Name()) && ((listing == sessionName && entry.IsDir()) || (listing == archiveMediaName && entry.Type().IsRegular())) {
						b, _ := json.Marshal(entry.Name())
						if _, e := io.WriteString(w, sep+string(b)); e != nil {
							return
						}
						sep = ","
					}
				}
				if err != nil {
					break
				}
			}
			io.WriteString(w, "]\n")
			return
		}
		if !st.Mode().IsRegular() || listing != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", mime)
		http.ServeContent(w, r, name, st.ModTime(), io.NewSectionReader(f, 0, st.Size()))
	})
}

// FFmpeg renames each .ts.tmp and the playlist only after closing it.
func recordOnce(ctx context.Context, dataDir string, input []string) error {
	archive := filepath.Join(dataDir, "archive")
	if err := os.MkdirAll(archive, 0700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(archive, time.Now().UTC().Format("20060102T150405Z")+"-")
	if err != nil {
		return err
	}
	defer os.Remove(dir) // only removes an empty session
	session := filepath.Base(dir)
	args := append([]string{"-nostdin", "-hide_banner", "-loglevel", "error"}, input...)
	args = append(args, "-map", "0:v:0", "-c:v", "copy", "-an", "-f", "hls", "-hls_time", "4", "-hls_list_size", "6", "-hls_start_number_source", "epoch_us", "-hls_flags", "temp_file+program_date_time+omit_endlist+discont_start", "-hls_segment_filename", "archive/"+session+"/%09d.ts", "-hls_base_url", "/archive/"+session+"/", "live.m3u8")
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	cmd.Dir = dataDir
	return cmd.Run() // FFmpeg diagnostics can contain the camera password.
}

func prune(root string, now time.Time) error { return pruneIndexed(root, now, nil) }
func pruneIndexed(root string, now time.Time, hot map[string]time.Time) error {
	archive := filepath.Join(root, "archive")
	archiveDir, err := os.OpenFile(archive, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer archiveDir.Close()
	sessions, err := archiveDir.ReadDir(-1)
	if err != nil {
		return err
	}
	cutoff := now.Add(-183 * 24 * time.Hour)
	for _, session := range sessions {
		if !session.IsDir() || !sessionName.MatchString(session.Name()) {
			continue
		}
		dir := filepath.Join(archive, session.Name())
		f, e := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
		if e != nil {
			return e
		}
		e = pruneSession(f, dir, cutoff, hot)
		f.Close()
		if e != nil {
			return e
		}
		if info, e := session.Info(); e == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(dir)
		}
	}
	return nil
}
func pruneSession(f *os.File, dir string, cutoff time.Time, hot map[string]time.Time) error {
	for {
		entries, err := f.ReadDir(256)
		for _, en := range entries {
			n := en.Name()
			// Only this serial maintenance worker owns cold temporaries. Any found during the walk survived an interrupted encode.
			if en.Type().IsRegular() && coldTempName.MatchString(n) {
				if e := os.Remove(filepath.Join(dir, n)); e != nil && !os.IsNotExist(e) {
					return e
				}
				continue
			}
			if !en.Type().IsRegular() || !(archiveMediaName.MatchString(n) || segmentName.MatchString(strings.TrimSuffix(n, ".tmp")) || strings.HasSuffix(n, ".json") && segmentName.MatchString(strings.TrimSuffix(n, ".json")+".ts")) {
				continue
			}
			st, e := en.Info()
			if os.IsNotExist(e) {
				continue
			}
			if e != nil {
				return e
			}
			if !st.ModTime().Before(cutoff) {
				if hot != nil && segmentName.MatchString(n) {
					hot[filepath.Join(dir, n)] = st.ModTime()
				}
				continue
			}
			if e = expireArchiveFile(filepath.Join(dir, n)); e != nil {
				return e
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

type config struct{ addr, password, source, dir string }

func settings() (config, error) {
	c := config{os.Getenv("LISTEN_ADDR"), os.Getenv("HTTP_PASSWORD"), os.Getenv("RTSP_URL"), os.Getenv("DATA_DIR")}
	if c.addr == "" {
		c.addr = "127.0.0.1:8080"
	}
	u, e := url.Parse(c.source)
	if e != nil || u.Hostname() == "" || (u.Scheme != "rtsp" && u.Scheme != "rtsps") {
		return config{}, errors.New("RTSP_URL must be an absolute RTSP camera URL")
	}
	if c.password == "" {
		return config{}, errors.New("HTTP_PASSWORD is required")
	}
	if !filepath.IsAbs(c.dir) {
		return config{}, errors.New("DATA_DIR must be an existing absolute directory")
	}
	return c, nil
}
func retryRecording(ctx context.Context, delay time.Duration, run func() error) {
	for ctx.Err() == nil {
		err := run()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Print("camera recorder failed; retrying (check camera, FFmpeg and storage)")
		} else {
			log.Print("camera stream ended; reconnecting")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}
func serve(ctx context.Context, c config) error {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return err
	}
	lock, err := os.Open(c.dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	st, err := lock.Stat()
	if err != nil || !st.IsDir() {
		return errors.New("DATA_DIR must be a directory")
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("cannot lock DATA_DIR; use one recorder per directory")
	}
	cold, err := coldSettings()
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", c.addr)
	if err != nil {
		return err
	}
	defer ln.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	dataDir := c.dir
	var wg sync.WaitGroup
	wg.Go(func() {
		retryRecording(ctx, 3*time.Second, func() error {
			return recordOnce(ctx, dataDir, []string{"-rtsp_transport", "tcp", "-timeout", "15000000", "-i", c.source})
		})
	})
	wg.Go(func() { coldLoop(ctx, dataDir, cold) })
	wg.Go(func() { analyticsLoop(ctx, dataDir) })
	srv := &http.Server{Handler: newHandler(dataDir, c.password), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second, WriteTimeout: 2 * time.Minute}
	done := make(chan struct{})
	go func() { <-ctx.Done(); srv.Close(); close(done) }()
	log.Printf("listening on %s", ln.Addr())
	err = srv.Serve(ln)
	cancel()
	<-done
	wg.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
func main() {
	syscall.Umask(0077)
	c, err := settings()
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err = serve(ctx, c); err != nil {
		log.Fatal(err)
	}
}
