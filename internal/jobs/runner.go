package jobs

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"yt-web-downloader/internal/ytdlp"
)

// runJob executes a job: it runs each yt-dlp pass, post-processes the
// resulting files (custom tags, final naming), writes the manifest, and
// sets the job's terminal state.
func (m *Manager) runJob(ctx context.Context, j *Job) {
	state, _, _, _ := j.Snapshot()
	if state != Queued {
		// job was deleted (or otherwise moved on) while queued
		return
	}

	jctx, cancel := context.WithCancel(ctx)
	j.mu.Lock()
	j.cancel = cancel
	j.mu.Unlock()
	defer cancel()

	j.setState(Running, "")

	cmds := ytdlp.BuildCommands(j.Opts, m.cfg.ProxyURL, m.cfg.CookiesFile)
	fail := func(err error) {
		j.setState(Failed, err.Error())
		_ = writeManifest(j.Dir, m.buildManifest(j, "error", err.Error()))
	}
	if err := m.downloadMedia(jctx, j, cmds); err != nil {
		fail(err)
		return
	}

	files, err := scanFiles(j.Dir)
	if err != nil {
		j.setState(Failed, err.Error())
		_ = writeManifest(j.Dir, m.buildManifest(j, "error", err.Error()))
		return
	}
	j.mu.Lock()
	j.Files = files
	j.mu.Unlock()

	_ = writeManifest(j.Dir, m.buildManifest(j, "done", ""))
	j.setState(Done, "")
}

// buildManifest snapshots j into a Manifest with the given status/error.
func (m *Manager) buildManifest(j *Job, status, errMsg string) Manifest {
	_, _, finishedAt, files := j.Snapshot()
	return Manifest{
		ID:         j.ID,
		URL:        j.Opts.URL,
		Title:      j.Title,
		Mode:       j.Opts.Mode,
		Status:     status,
		Error:      errMsg,
		Files:      files,
		CreatedAt:  j.CreatedAt,
		FinishedAt: finishedAt,
	}
}

// runPass runs one yt-dlp invocation, streaming merged stdout+stderr lines
// as events. Exit code 1 counts as success if at least one unprocessed
// media file for this pass already exists in dir (yt-dlp uses exit 1 for
// partial playlist failures under --ignore-errors); any other non-zero
// exit, or context cancellation, is an error.
func runPass(ctx context.Context, j *Job, pass, dir string, args []string) error {
	cmd := exec.CommandContext(ctx, "yt-dlp", args...)
	cmd.Dir = dir

	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		pw.Close()
		return err
	}

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
		pw.Close()
	}()

	scanner := bufio.NewScanner(pr)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		j.publish(ytdlp.ParseLine(scanner.Text()))
	}

	if serr := scanner.Err(); serr != nil {
		j.publish(ytdlp.Event{Type: "log", Line: "WARN: reading yt-dlp output failed, aborting pass: " + serr.Error()})
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		// Drain whatever the child (or the internal stdout-copy goroutine)
		// is still trying to write, so it can observe EOF/kill and unblock;
		// otherwise cmd.Wait() below would never return.
		_, _ = io.Copy(io.Discard, pr)
		<-waitDone
		return fmt.Errorf("reading yt-dlp output: %w", serr)
	}

	waitErr := <-waitDone
	if waitErr == nil {
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		if exitErr.ExitCode() == 1 && hasMediaFile(dir, passExts[pass]) {
			j.publish(ytdlp.Event{Type: "log", Line: "WARN: pass exited 1 (partial failures), but media files were produced; continuing"})
			return nil
		}
		return fmt.Errorf("yt-dlp exited with code %d", exitErr.ExitCode())
	}
	return waitErr
}

// hasMediaFile reports whether dir contains at least one file that is a
// not-yet-post-processed output of the given pass: its extension must be
// in exts (the pass's whitelist) and its name must still carry the
// "[videoID]" segment that postProcess strips when it renames a file. This
// keeps the check pass-scoped, so an earlier pass's (already renamed)
// output can't mask a later pass that produced nothing.
func hasMediaFile(dir string, exts map[string]bool) bool {
	if len(exts) == 0 {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !exts[strings.ToLower(filepath.Ext(name))] {
			continue
		}
		if !idFileRe.MatchString(name) {
			continue
		}
		return true
	}
	return false
}

var idFileRe = regexp.MustCompile(`\[([A-Za-z0-9_-]{11})\]\.[^.]+$`)

var passExts = map[string]map[string]bool{
	"audio": {".opus": true, ".ogg": true, ".mp3": true, ".m4a": true, ".webm": true},
	"video": {".mp4": true, ".mkv": true, ".webm": true},
	"av":    {".mp4": true, ".mkv": true, ".webm": true},
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

func isMediaFile(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	return passExts["audio"][ext] || passExts["video"][ext] || passExts["av"][ext]
}

// scanFiles lists the (non-directory) contents of dir as sorted FileInfo.
func scanFiles(dir string) ([]FileInfo, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []FileInfo
	for _, e := range entries {
		if !e.Type().IsRegular() || !isMediaFile(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, FileInfo{Name: e.Name(), Size: info.Size()})
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, nil
}

var idSuffixRe = regexp.MustCompile(` \[[A-Za-z0-9_-]{11}\]$`)

// finalName turns "Chan - Title [abcdefghijk].opus" + "audio opus"
// into "Chan - Title - audio opus.ogg".
func finalName(orig, suffix string) string {
	ext := filepath.Ext(orig)
	base := strings.TrimSuffix(orig, ext)
	base = idSuffixRe.ReplaceAllString(base, "")
	if ext == ".opus" {
		ext = ".ogg"
	}
	return base + " - " + suffix + ext
}

// finalNameKeepID is like finalName but preserves the " [id]" segment,
// used to avoid collisions when two source files would otherwise map to
// the same destination name.
func finalNameKeepID(orig, suffix string) string {
	ext := filepath.Ext(orig)
	base := strings.TrimSuffix(orig, ext)
	if ext == ".opus" {
		ext = ".ogg"
	}
	return base + " - " + suffix + ext
}
