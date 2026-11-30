package ytapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestFetchArchivePreservesRequestedResources(t *testing.T) {
	const (
		playlist = `{"id":"playlist","snippet":{"title":"Songs"},"contentDetails":{"itemCount":4},"status":{"privacyStatus":"unlisted"}}`
		first    = `{"id":"first","snippet":{"resourceId":{"kind":"youtube#video","videoId":"song"},"position":0},"status":{"privacyStatus":"public"}}`
		second   = `{"id":"second","contentDetails":{"videoId":"song"},"snippet":{"position":2}}`
		hidden   = `{"id":"third","snippet":{"resourceId":{"kind":"youtube#video","videoId":"hidden"},"position":3}}`
		unwanted = `{"id":"unwanted","contentDetails":{"videoId":"other"},"snippet":{"position":1}}`
		video    = `{"id":"song","snippet":{"title":"Song"},"contentDetails":{"duration":"PT3M"},"status":{"privacyStatus":"public"},"statistics":{"viewCount":"123"},"localizations":{"en":{"title":"Song"}},"paidProductPlacementDetails":{"hasPaidProductPlacement":false},"recordingDetails":{"recordingDate":"2018-09-01T00:00:00Z"},"topicDetails":{"topicCategories":["https://en.wikipedia.org/wiki/Music"]}}`
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != http.MethodGet || r.Header.Get("X-Goog-Api-Key") != "test-key" || q.Has("key") {
			t.Errorf("unexpected request method or credential placement for %s", r.URL.Path)
		}
		switch r.URL.Path {
		case "/playlists":
			if q.Get("id") != "playlist" || q.Get("part") != "snippet,contentDetails,status" {
				t.Errorf("unexpected playlist query: %v", q)
			}
			fmt.Fprintf(w, `{"items":[%s]}`, playlist)
		case "/playlistItems":
			if q.Get("playlistId") != "playlist" || q.Get("part") != "snippet,contentDetails,status" || q.Get("maxResults") != "50" {
				t.Errorf("unexpected membership query: %v", q)
			}
			switch q.Get("pageToken") {
			case "":
				fmt.Fprintf(w, `{"nextPageToken":"page+/=2","items":[%s,%s]}`, first, unwanted)
			case "page+/=2":
				fmt.Fprintf(w, `{"items":[%s,%s]}`, second, hidden)
			default:
				t.Errorf("unexpected page token: %q", q.Get("pageToken"))
				w.WriteHeader(http.StatusBadRequest)
			}
		case "/videos":
			if q.Get("id") != "song,hidden" || q.Get("part") != "snippet,contentDetails,status,statistics,localizations,paidProductPlacementDetails,recordingDetails,topicDetails" {
				t.Errorf("unexpected video query: %v", q)
			}
			fmt.Fprintf(w, `{"items":[%s,{"id":"other"}]}`, video)
		default:
			t.Errorf("unexpected request path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	archive, err := fetchArchive(context.Background(), server.Client(), server.URL, "test-key", "playlist", []string{"song", "hidden", "song"})
	if err != nil {
		t.Fatal(err)
	}
	if string(archive.Playlist) != playlist {
		t.Errorf("unexpected playlist: %s", archive.Playlist)
	}
	wantMemberships := map[string][]json.RawMessage{
		"song":   {json.RawMessage(first), json.RawMessage(second)},
		"hidden": {json.RawMessage(hidden)},
	}
	if !reflect.DeepEqual(archive.Memberships, wantMemberships) {
		t.Errorf("unexpected memberships: %v", archive.Memberships)
	}
	if missing, requested := archive.Videos["hidden"]; !requested || missing != nil || len(archive.Videos) != 2 || string(archive.Videos["song"]) != video {
		t.Errorf("unexpected videos: %v", archive.Videos)
	}
}

func TestFetchArchiveBatchesVideoRequests(t *testing.T) {
	var ids []string
	var memberships []map[string]any
	for i := range 51 {
		id := fmt.Sprintf("video%02d", i)
		ids = append(ids, id)
		memberships = append(memberships, map[string]any{"contentDetails": map[string]string{"videoId": id}})
	}
	requests := make(chan []string, 52)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/playlists":
			fmt.Fprint(w, `{"items":[{"id":"playlist"}]}`)
		case "/playlistItems":
			if r.URL.Query().Get("pageToken") == "last" {
				json.NewEncoder(w).Encode(map[string]any{"items": memberships[50:]})
			} else {
				json.NewEncoder(w).Encode(map[string]any{"items": memberships[:50], "nextPageToken": "last"})
			}
		case "/videos":
			batch := strings.Split(r.URL.Query().Get("id"), ",")
			requests <- batch
			if len(batch) > 50 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			videos := make([]map[string]string, 0, len(batch))
			for _, id := range batch {
				videos = append(videos, map[string]string{"id": id})
			}
			json.NewEncoder(w).Encode(map[string]any{"items": videos})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	archive, err := fetchArchive(context.Background(), server.Client(), server.URL, "test-key", "playlist", ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(requests) != 2 {
		t.Fatalf("got %d video requests, want 2", len(requests))
	}
	if first, second := <-requests, <-requests; !reflect.DeepEqual(first, ids[:50]) || !reflect.DeepEqual(second, ids[50:]) {
		t.Errorf("unexpected batches: %v, %v", first, second)
	}
	for _, id := range ids {
		if string(archive.Videos[id]) != fmt.Sprintf(`{"id":%q}`, id) {
			t.Errorf("missing video %s in archive", id)
		}
	}
}

func TestFetchArchiveRequiresPlaylistAndMemberships(t *testing.T) {
	for _, tc := range []struct {
		name     string
		playlist string
		wantErr  string
	}{
		{"missing playlist", `{"items":[]}`, "playlist not found"},
		{"mismatched playlist", `{"items":[{"id":"other"}]}`, "playlist not found"},
		{"missing membership", `{"items":[{"id":"playlist"}]}`, "membership"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/playlists":
					fmt.Fprint(w, tc.playlist)
				case "/playlistItems":
					fmt.Fprint(w, `{"items":[{"contentDetails":{"videoId":"present"}}]}`)
				default:
					t.Errorf("unexpected request for %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			_, err := fetchArchive(context.Background(), server.Client(), server.URL, "test-key", "playlist", []string{"present", "missing"})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("got %v, want error about %s", err, tc.wantErr)
			}
		})
	}
}

func TestFetchArchiveRedactsErrors(t *testing.T) {
	const key = "sensitive-api-key"
	const proxy = "https://proxy-user:proxy-password@proxy.invalid"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect-target" {
			t.Error("archive request followed a redirect")
			return
		}
		switch r.URL.Query().Get("id") {
		case "reject":
			w.WriteHeader(http.StatusForbidden)
		case "redirect":
			http.Redirect(w, r, "/redirect-target", http.StatusTemporaryRedirect)
			return
		}
		fmt.Fprintf(w, `{"items":"%s %s"}`, r.Header.Get("X-Goog-Api-Key"), proxy)
	}))
	defer server.Close()

	for _, tc := range []struct {
		name   string
		client *http.Client
		id     string
		want   string
	}{
		{"API error", server.Client(), "reject", "403"},
		{"redirect", server.Client(), "redirect", "307"},
		{"decode error", server.Client(), "invalid resource", "invalid list response"},
		{"transport error", &http.Client{Transport: archiveRoundTripper(func(r *http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("could not reach %s through %s with key %s", r.URL, proxy, r.Header.Get("X-Goog-Api-Key"))
		})}, "playlist", "request failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := fetchArchive(context.Background(), tc.client, server.URL, key, tc.id, []string{"song"})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want error containing %q", err, tc.want)
			}
			for _, secret := range []string{key, "proxy-user", "proxy-password", server.URL} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error exposes credentials or request URL: %v", err)
				}
			}
		})
	}
}

type archiveRoundTripper func(*http.Request) (*http.Response, error)

func (f archiveRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
