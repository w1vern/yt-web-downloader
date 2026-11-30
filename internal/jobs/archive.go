package jobs

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"yt-web-downloader/internal/ytapi"
	"yt-web-downloader/internal/ytdlp"
)

//go:embed archive_writer.py
var archiveWriter string

type archiveTrack struct {
	name, id, thumbnail string
}

func collectArchiveTracks(inputDir string) ([]archiveTrack, error) {
	files, err := os.ReadDir(inputDir)
	if err != nil {
		return nil, err
	}
	thumbnails := make(map[string]string)
	for _, file := range files {
		name := file.Name()
		ext := filepath.Ext(name)
		switch strings.ToLower(ext) {
		case ".jpg", ".jpeg", ".png", ".webp", ".avif", ".gif":
			thumbnails[strings.TrimSuffix(name, ext)] = filepath.Join(inputDir, name)
		}
	}
	var tracks []archiveTrack
	seen := make(map[string]bool)
	for _, file := range files {
		name := file.Name()
		match := idFileRe.FindStringSubmatch(name)
		if file.IsDir() || match == nil {
			continue
		}
		ext := strings.ToLower(filepath.Ext(name))
		if !passExts["audio"][ext] {
			continue
		}
		id := match[1]
		if ext != ".opus" && ext != ".ogg" && ext != ".m4a" {
			return nil, fmt.Errorf("archive track %s has unsupported audio container %s", id, ext)
		}
		if seen[id] {
			return nil, fmt.Errorf("archive track %s produced multiple audio files", id)
		}
		seen[id] = true
		tracks = append(tracks, archiveTrack{name, id, thumbnails[id]})
	}
	if len(tracks) == 0 {
		return nil, fmt.Errorf("no audio was downloaded for the archive")
	}
	return tracks, nil
}

func finishArchive(ctx context.Context, dir, inputDir string, tracks []archiveTrack, metadata ytapi.Archive) error {
	stage, err := os.MkdirTemp(inputDir, "export-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	for _, track := range tracks {
		name := track.name
		if strings.EqualFold(filepath.Ext(name), ".opus") {
			name = name[:len(name)-len(".opus")] + ".ogg"
		}
		out := filepath.Join(stage, name)
		if err := os.Rename(filepath.Join(inputDir, track.name), out); err != nil {
			return err
		}
		payload := map[string]any{
			"schema": 1,
			"youtube": map[string]any{
				"id": track.id, "url": "https://www.youtube.com/watch?v=" + track.id,
				"google_video": metadata.Videos[track.id],
			},
			"playlist": map[string]any{
				"google_playlist": metadata.Playlist, "memberships": metadata.Memberships[track.id],
			},
		}
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		python := "python3"
		if runtime.GOOS == "windows" {
			python = "python"
		}
		cmd := exec.CommandContext(ctx, python, "-c", archiveWriter, out,
			filepath.Join(inputDir, track.id+".info.json"), track.thumbnail, filepath.Join(stage, track.id))
		cmd.Stdin = bytes.NewReader(data)
		if log, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("archive track %s: %w: %s", track.id, err, truncate(strings.TrimSpace(string(log)), 240))
		}
	}
	files, err := os.ReadDir(stage)
	if err != nil {
		return err
	}
	for _, file := range files {
		dst := filepath.Join(dir, file.Name())
		if _, err := os.Lstat(dst); !os.IsNotExist(err) {
			return fmt.Errorf("archive destination already exists or is inaccessible: %s", file.Name())
		}
	}
	for _, file := range files {
		if err := os.Rename(filepath.Join(stage, file.Name()), filepath.Join(dir, file.Name())); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) runArchive(ctx context.Context, job *Job, args []string) error {
	inputDir, err := os.MkdirTemp(filepath.Dir(job.Dir), ".archive-input-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(inputDir)
	if err := runPass(ctx, job, "audio", inputDir, args); err != nil {
		return err
	}
	tracks, err := collectArchiveTracks(inputDir)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(tracks))
	for _, track := range tracks {
		ids = append(ids, track.id)
	}
	job.publish(ytdlp.Event{Type: "log", Line: "Fetching YouTube playlist metadata..."})
	metadata, err := ytapi.FetchArchive(ctx, m.cfg.GoogleAPIKey, ytdlp.PlaylistID(job.Opts.URL), m.cfg.ProxyURL, ids)
	if err != nil {
		return err
	}
	return finishArchive(ctx, job.Dir, inputDir, tracks, metadata)
}
