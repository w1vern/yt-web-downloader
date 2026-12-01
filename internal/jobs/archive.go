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

type mediaTrack struct {
	pass, source, id, info, thumbnail string
}

func collectMediaTracks(inputDir, pass string, opts ytdlp.Options) ([]mediaTrack, error) {
	files, err := os.ReadDir(inputDir)
	if err != nil {
		return nil, err
	}
	type sidecars struct {
		info, multipleThumbnails bool
		thumbnail                string
	}
	byID := make(map[string]sidecars)
	for _, file := range files {
		if !file.Type().IsRegular() {
			continue
		}
		name := file.Name()
		if id, ok := strings.CutSuffix(name, ".info.json"); ok {
			s := byID[id]
			s.info = true
			byID[id] = s
			continue
		}
		ext := filepath.Ext(name)
		switch strings.ToLower(ext) {
		case ".jpg", ".jpeg", ".png", ".webp", ".avif", ".gif":
			id := strings.TrimSuffix(name, ext)
			s := byID[id]
			s.multipleThumbnails = s.thumbnail != ""
			s.thumbnail = name
			byID[id] = s
		}
	}
	var tracks []mediaTrack
	seen := make(map[string]bool)
	for _, file := range files {
		name := file.Name()
		ext := strings.ToLower(filepath.Ext(name))
		if !isMediaFile(name) {
			continue
		}
		match := idFileRe.FindStringSubmatch(name)
		if file.IsDir() || match == nil {
			continue
		}
		id := match[1]
		allowed := pass == "audio" && (ext == ".opus" || ext == ".ogg" || ext == ".m4a") ||
			(pass == "video" || pass == "av") && ext == ".mkv"
		if !allowed {
			return nil, fmt.Errorf("archive %s track %s has unsupported container %s", pass, id, ext)
		}
		if seen[id] {
			return nil, fmt.Errorf("archive %s pass produced multiple media files for %s", pass, id)
		}
		if !file.Type().IsRegular() {
			return nil, fmt.Errorf("archive %s track %s is not a regular file", pass, id)
		}
		s := byID[id]
		var info, thumbnail string
		if opts.NeedsVideoInfo() {
			if !s.info {
				return nil, fmt.Errorf("%s track %s is missing its metadata", pass, id)
			}
			info = filepath.Join(inputDir, id+".info.json")
		}
		if opts.EmbedThumbnail {
			if s.multipleThumbnails {
				return nil, fmt.Errorf("%s track %s has multiple thumbnails", pass, id)
			}
			if s.thumbnail != "" {
				thumbnail = filepath.Join(inputDir, s.thumbnail)
			}
		}
		seen[id] = true
		tracks = append(tracks, mediaTrack{pass: pass, source: filepath.Join(inputDir, name), id: id, info: info, thumbnail: thumbnail})
	}
	if len(tracks) == 0 {
		return nil, fmt.Errorf("no archive media was downloaded for the %s pass", pass)
	}
	return tracks, nil
}

func finishMedia(ctx context.Context, dir, inputRoot string, tracks []mediaTrack, metadata ytapi.Archive, opts ytdlp.Options) error {
	stage, err := os.MkdirTemp(inputRoot, "export-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)

	optionsJSON, err := json.Marshal(map[string]bool{
		"embed_thumbnail":  opts.EmbedThumbnail,
		"archive_metadata": opts.ArchiveMetadata,
		"embed_metadata":   opts.EmbedMetadata,
		"tag_url_date":     opts.TagURLDate,
		"tag_playlist":     opts.TagPlaylist,
	})
	if err != nil {
		return err
	}
	optionsArg := string(optionsJSON)
	python := "python3"
	if runtime.GOOS == "windows" {
		python = "python"
	}
	for _, track := range tracks {
		orig := filepath.Base(track.source)
		ext := strings.ToLower(filepath.Ext(orig))
		suffix := ytdlp.TypeSuffix(track.pass, ext, opts)
		name := finalName(orig, suffix)
		if _, err := os.Lstat(filepath.Join(stage, name)); err == nil {
			name = finalNameKeepID(orig, suffix)
		} else if !os.IsNotExist(err) {
			return err
		}
		out := filepath.Join(stage, name)
		if err := os.Rename(track.source, out); err != nil {
			return fmt.Errorf("stage %s track %s: %w", track.pass, track.id, err)
		}
		if !opts.NeedsVideoInfo() && !opts.TagPlaylist {
			continue
		}
		youtube := map[string]any{
			"id": track.id, "url": "https://www.youtube.com/watch?v=" + track.id,
		}
		payload := map[string]any{"schema": 1, "youtube": youtube}
		if opts.TagPlaylist {
			youtube["google_video"] = metadata.Videos[track.id]
			payload["playlist"] = map[string]any{
				"google_playlist": metadata.Playlist, "memberships": metadata.Memberships[track.id],
			}
		}
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		cmd := exec.CommandContext(ctx, python, "-c", archiveWriter, out, track.info, track.thumbnail, optionsArg)
		cmd.Stdin = bytes.NewReader(data)
		if log, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("write metadata for %s track %s: %w: %s", track.pass, track.id, err, truncate(strings.TrimSpace(string(log)), 240))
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

func (m *Manager) downloadMedia(ctx context.Context, job *Job, commands [][]string) error {
	passes := ytdlp.PassLabels(job.Opts)
	if len(commands) != len(passes) {
		return fmt.Errorf("download has %d commands for %d passes", len(commands), len(passes))
	}
	// The janitor deletes unregistered directories under JobsDir. Keep this
	// workspace inside its owning job so it lives for the entire download.
	inputRoot, err := os.MkdirTemp(job.Dir, ".download-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(inputRoot)

	var tracks []mediaTrack
	for i, pass := range passes {
		inputDir := filepath.Join(inputRoot, pass)
		if err := os.Mkdir(inputDir, 0o700); err != nil {
			return err
		}
		job.publish(ytdlp.Event{Type: "log", Line: "=== pass " + pass + " ==="})
		if err := runPass(ctx, job, pass, inputDir, commands[i]); err != nil {
			return fmt.Errorf("%s pass: %w", pass, err)
		}
		passTracks, err := collectMediaTracks(inputDir, pass, job.Opts)
		if err != nil {
			return fmt.Errorf("collect %s pass: %w", pass, err)
		}
		tracks = append(tracks, passTracks...)
	}
	var metadata ytapi.Archive
	if job.Opts.TagPlaylist {
		ids := make([]string, 0, len(tracks))
		seen := make(map[string]bool, len(tracks))
		for _, track := range tracks {
			if !seen[track.id] {
				ids = append(ids, track.id)
				seen[track.id] = true
			}
		}
		job.publish(ytdlp.Event{Type: "log", Line: "Fetching YouTube playlist metadata..."})
		metadata, err = ytapi.FetchArchive(ctx, m.cfg.GoogleAPIKey, ytdlp.PlaylistID(job.Opts.URL), m.cfg.ProxyURL, ids)
		if err != nil {
			return err
		}
	}
	return finishMedia(ctx, job.Dir, inputRoot, tracks, metadata, job.Opts)
}
