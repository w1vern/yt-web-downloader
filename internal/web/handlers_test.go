package web

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"yt-web-downloader/internal/config"
	"yt-web-downloader/internal/jobs"
	"yt-web-downloader/internal/ytdlp"
)

func TestCreateJobMetadataWithoutAPIKey(t *testing.T) {
	cfg := &config.Config{DataDir: t.TempDir()}
	s := &Server{cfg: cfg, mgr: jobs.NewManager(cfg)}
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{"video archive", `{"options":{"url":"https://www.youtube.com/watch?v=dQw4w9WgXcQ","mode":"audio","archive_metadata":true}}`, http.StatusCreated},
		{"playlist archive", `{"options":{"url":"https://www.youtube.com/playlist?list=PL123","mode":"audio","is_playlist":true,"archive_metadata":true}}`, http.StatusCreated},
		{"Google playlist metadata", `{"options":{"url":"https://www.youtube.com/playlist?list=PL123","mode":"audio","is_playlist":true,"tag_playlist":true}}`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/jobs", strings.NewReader(tc.body))
			w := httptest.NewRecorder()
			s.handleCreateJob(w, r)
			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d; response: %s", w.Code, tc.want, w.Body)
			}
		})
	}
}

func TestHandleFileServesOnlyReadyOutputs(t *testing.T) {
	cfg := &config.Config{DataDir: t.TempDir()}
	s := &Server{cfg: cfg, mgr: jobs.NewManager(cfg)}
	j, err := s.mgr.Create(ytdlp.Options{}, "Test")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"track.ogg", "track.info.json"} {
		if err := os.WriteFile(filepath.Join(j.Dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	j.Files = []jobs.FileInfo{{Name: "track.ogg", Size: int64(len("track.ogg"))}}
	for _, tc := range []struct {
		name  string
		state jobs.State
		want  int
	}{
		{"track.ogg", jobs.Running, http.StatusNotFound},
		{"track.ogg", jobs.Done, http.StatusOK},
		{"track.info.json", jobs.Done, http.StatusNotFound},
	} {
		j.State = tc.state
		r := httptest.NewRequest(http.MethodGet, "/api/jobs/"+j.ID+"/files/"+tc.name, nil)
		r.SetPathValue("id", j.ID)
		r.SetPathValue("name", tc.name)
		w := httptest.NewRecorder()
		s.handleFile(w, r)
		if w.Code != tc.want {
			t.Errorf("serving %s in state %s: status = %d, want %d", tc.name, tc.state, w.Code, tc.want)
		}
	}
}
