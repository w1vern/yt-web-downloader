package ytapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

const (
	archiveAPIBaseURL    = "https://www.googleapis.com/youtube/v3"
	archivePlaylistParts = "snippet,contentDetails,status"
	archiveVideoParts    = "snippet,contentDetails,status,statistics,localizations,paidProductPlacementDetails,recordingDetails,topicDetails"
)

// Archive holds the raw public YouTube resources for the requested playlist videos.
// Memberships are keyed by video ID and retain each playlist occurrence in API order.
// Videos contains a nil RawMessage for each requested video unavailable to the API key.
type Archive struct {
	Playlist    json.RawMessage
	Memberships map[string][]json.RawMessage
	Videos      map[string]json.RawMessage
}

// FetchArchive fetches public metadata for a playlist and the requested videos.
func FetchArchive(ctx context.Context, apiKey, playlistID, proxyURL string, videoIDs []string) (Archive, error) {
	return fetchArchive(ctx, NewHTTPClient(proxyURL), archiveAPIBaseURL, apiKey, playlistID, videoIDs)
}

type archiveRequester struct {
	client  *http.Client
	baseURL string
	apiKey  string
}

type archivePage struct {
	Items         []json.RawMessage `json:"items"`
	NextPageToken string            `json:"nextPageToken"`
}

type archiveResourceID struct {
	ID string `json:"id"`
}

type archiveMembershipID struct {
	ContentDetails struct {
		VideoID string `json:"videoId"`
	} `json:"contentDetails"`
	Snippet struct {
		ResourceID struct {
			VideoID string `json:"videoId"`
		} `json:"resourceId"`
	} `json:"snippet"`
}

func fetchArchive(ctx context.Context, client *http.Client, baseURL, apiKey, playlistID string, videoIDs []string) (Archive, error) {
	apiClient := *client
	// The API key is a custom header that Go would otherwise forward on redirects.
	apiClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	api := archiveRequester{client: &apiClient, baseURL: baseURL, apiKey: apiKey}

	playlists, err := api.list(ctx, "playlists", url.Values{
		"id":   {playlistID},
		"part": {archivePlaylistParts},
	})
	if err != nil {
		return Archive{}, err
	}
	var archive Archive
	for _, raw := range playlists.Items {
		var item archiveResourceID
		if json.Unmarshal(raw, &item) != nil {
			return Archive{}, errors.New("youtube api playlists: invalid playlist resource")
		}
		if item.ID == playlistID {
			archive.Playlist = raw
			break
		}
	}
	if archive.Playlist == nil {
		return Archive{}, errors.New("youtube api: playlist not found")
	}

	archive.Memberships = make(map[string][]json.RawMessage, len(videoIDs))
	archive.Videos = make(map[string]json.RawMessage, len(videoIDs))
	if len(videoIDs) == 0 {
		return archive, nil
	}
	for _, id := range videoIDs {
		archive.Memberships[id] = nil
	}
	query := url.Values{
		"playlistId": {playlistID},
		"part":       {archivePlaylistParts},
		"maxResults": {"50"},
	}
	for {
		page, err := api.list(ctx, "playlistItems", query)
		if err != nil {
			return Archive{}, err
		}
		for _, raw := range page.Items {
			var item archiveMembershipID
			if json.Unmarshal(raw, &item) != nil {
				return Archive{}, errors.New("youtube api playlistItems: invalid playlist item resource")
			}
			id := item.ContentDetails.VideoID
			if id == "" {
				id = item.Snippet.ResourceID.VideoID
			}
			if occurrences, requested := archive.Memberships[id]; requested {
				archive.Memberships[id] = append(occurrences, raw)
			}
		}
		if page.NextPageToken == "" {
			break
		}
		query.Set("pageToken", page.NextPageToken)
	}
	for _, occurrences := range archive.Memberships {
		if len(occurrences) == 0 {
			return Archive{}, errors.New("youtube api: missing playlist membership for a requested video")
		}
	}

	var videoBatch [50]string
	for len(videoIDs) > 0 {
		batch := videoBatch[:0]
		for len(videoIDs) > 0 && len(batch) < len(videoBatch) {
			id := videoIDs[0]
			videoIDs = videoIDs[1:]
			if _, seen := archive.Videos[id]; !seen {
				archive.Videos[id] = nil
				batch = append(batch, id)
			}
		}
		if len(batch) == 0 {
			break
		}
		page, err := api.list(ctx, "videos", url.Values{
			"id":   {strings.Join(batch, ",")},
			"part": {archiveVideoParts},
		})
		if err != nil {
			return Archive{}, err
		}
		for _, raw := range page.Items {
			var item archiveResourceID
			if json.Unmarshal(raw, &item) != nil {
				return Archive{}, errors.New("youtube api videos: invalid video resource")
			}
			if _, requested := archive.Videos[item.ID]; requested {
				archive.Videos[item.ID] = raw
			}
		}
	}
	return archive, nil
}

func (api archiveRequester) list(ctx context.Context, resource string, query url.Values) (archivePage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, api.baseURL+"/"+resource+"?"+query.Encode(), nil)
	if err != nil {
		return archivePage{}, fmt.Errorf("youtube api %s: invalid request", resource)
	}
	req.Header.Set("X-Goog-Api-Key", api.apiKey)
	resp, err := api.client.Do(req)
	if err != nil {
		if err := ctx.Err(); err != nil {
			return archivePage{}, err
		}
		// Transport errors can contain proxy credentials or the request URL.
		return archivePage{}, fmt.Errorf("youtube api %s: request failed", resource)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return archivePage{}, fmt.Errorf("youtube api %s: HTTP %d", resource, resp.StatusCode)
	}
	var page archivePage
	if json.NewDecoder(resp.Body).Decode(&page) != nil {
		return archivePage{}, fmt.Errorf("youtube api %s: invalid list response", resource)
	}
	return page, nil
}
