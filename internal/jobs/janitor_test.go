package jobs

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"yt-web-downloader/internal/config"
	"yt-web-downloader/internal/ytdlp"
)

func TestShouldDelete(t *testing.T) {
	now := time.Now()
	ttl := time.Hour
	cases := []struct {
		known bool
		st    State
		fin   time.Time
		want  bool
	}{
		{false, "", time.Time{}, true},                     // orphan dir
		{true, Running, time.Time{}, false},                // running — never
		{true, Queued, time.Time{}, false},                 // queued — never
		{true, Done, now.Add(-2 * time.Hour), true},        // expired
		{true, Done, now.Add(-10 * time.Minute), false},    // fresh
		{true, Failed, now.Add(-2 * time.Hour), true},      // failed expired
	}
	for i, c := range cases {
		if got := shouldDelete(c.known, c.st, c.fin, ttl, now); got != c.want {
			t.Errorf("case %d: got %v want %v", i, got, c.want)
		}
	}
}

func TestDownloadSurvivesJanitorSweepBetweenTracks(t *testing.T) {
	for _, tool := range []string{"yt-dlp", "ffmpeg"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("requires %s", tool)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	audio, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=duration=0.1",
		"-c:a", "libopus", "-f", "ogg", "-").Output()
	if err != nil {
		t.Fatal(err)
	}

	manager := NewManager(&config.Config{DataDir: t.TempDir(), FileTTL: time.Hour})
	job, err := manager.Create(ytdlp.Options{Mode: "audio"}, "Local tracks")
	if err != nil {
		t.Fatal(err)
	}
	job.setState(Running, "")
	orphan := filepath.Join(manager.JobsDir(), "orphan")
	if err := os.Mkdir(orphan, 0o700); err != nil {
		t.Fatal(err)
	}
	var sweep sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/zyxwvutsrqp.ogg" {
			sweep.Do(func() { manager.sweep(job.CreatedAt.Add(2 * time.Hour)) })
		}
		w.Header().Set("Content-Type", "audio/ogg")
		http.ServeContent(w, r, r.URL.Path, time.Time{}, bytes.NewReader(audio))
	}))
	defer server.Close()
	args := []string{"--ignore-config", "--proxy", "", "-o", "%(id)s [%(id)s].%(ext)s",
		server.URL + "/abcdefghijk.ogg", server.URL + "/zyxwvutsrqp.ogg"}
	if err := manager.downloadMedia(ctx, job, [][]string{args}); err != nil {
		t.Fatalf("download interrupted by janitor: %v", err)
	}
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("janitor did not remove the orphan: %v", err)
	}
	entries, err := os.ReadDir(job.Dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("want two finished tracks and no staging files, got %v: %v", entries, err)
	}
	for _, entry := range entries {
		got, err := os.ReadFile(filepath.Join(job.Dir, entry.Name()))
		if err != nil || !bytes.Equal(got, audio) {
			t.Fatalf("incomplete output %q: %v", entry.Name(), err)
		}
	}
	job.setState(Done, "")
	_, _, finishedAt, _ := job.Snapshot()
	manager.sweep(finishedAt.Add(2 * time.Hour))
	if _, err := os.Stat(job.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("janitor did not remove the expired job: %v", err)
	}
}
