package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"yt-web-downloader/internal/ytapi"
)

func TestPlaylistArchiveMedia(t *testing.T) {
	python := "python3"
	if runtime.GOOS == "windows" {
		python = "python"
	}
	if err := exec.Command(python, "-c", "import mutagen, PIL").Run(); err != nil {
		t.Skip("requires Python, Mutagen and Pillow")
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg")
	}
	ctx := context.Background()
	for _, format := range []struct{ ext, codec, label string }{
		{".opus", "libopus", "ogg"}, {".m4a", "aac", "m4a"},
	} {
		t.Run(format.label, func(t *testing.T) {
			dir, input := t.TempDir(), t.TempDir()
			id := "dQw4w9WgXcQ"
			name := "Ch - Example [" + id + "]" + format.ext
			source := filepath.Join(input, name)
			if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=duration=0.12", "-c:a", format.codec, "-metadata", "title=Do not keep", source).CombinedOutput(); err != nil {
				t.Fatalf("generate fixture: %v: %s", err, out)
			}
			fingerprint := func(path string) []byte {
				t.Helper()
				out, err := exec.Command("ffmpeg", "-v", "error", "-i", path, "-map", "0:a:0", "-c", "copy", "-f", "hash", "-hash", "sha256", "-").Output()
				if err != nil {
					t.Fatal(err)
				}
				return out
			}
			before := fingerprint(source)
			thumbnail := filepath.Join(input, id+".png")
			if out, err := exec.Command(python, "-c", `import sys; from PIL import Image; Image.new('RGB', (32, 16), 'red').save(sys.argv[1])`, thumbnail).CombinedOutput(); err != nil {
				t.Fatalf("generate image fixture: %v: %s", err, out)
			}
			info := `{"id":"` + id + `","title":"Source title","description":"` + strings.Repeat("line of text ", 12000) + `","http_headers":{"Cookie":"probe-session"},"formats":[{"format_id":"251","url":"https://media.test/probe-signed-url","filesize":1234}],"thumbnail":"https://i.ytimg.com/vi/test/hqdefault.jpg?probe-secret"}`
			if err := os.WriteFile(filepath.Join(input, id+".info.json"), []byte(info), 0o600); err != nil {
				t.Fatal(err)
			}
			metadata := ytapi.Archive{
				Playlist:    json.RawMessage(`{"id":"PLfake","snippet":{"title":"Playlist"}}`),
				Memberships: map[string][]json.RawMessage{id: {json.RawMessage(`{"id":"item","snippet":{"position":2}}`)}},
				Videos:      map[string]json.RawMessage{id: json.RawMessage(`{"id":"dQw4w9WgXcQ","statistics":{"viewCount":"12"}}`)},
			}
			tracks, err := collectArchiveTracks(input)
			if err != nil || len(tracks) != 1 {
				t.Fatalf("matching audio: %v, %v", tracks, err)
			}
			if err := finishArchive(ctx, dir, input, tracks, metadata); err != nil {
				t.Fatal(err)
			}
			files, err := scanFiles(dir)
			if err != nil || len(files) != 3 {
				t.Fatalf("archive downloads: %v, %v", files, err)
			}
			var exported string
			for _, file := range files {
				if filepath.Ext(file.Name) == "."+format.label {
					exported = filepath.Join(dir, file.Name)
				}
			}
			if exported == "" || !bytes.Equal(before, fingerprint(exported)) {
				t.Fatal("export did not preserve the encoded audio")
			}
			verify := `
import json, pathlib, sys
from mutagen import File
from mutagen.flac import Picture
from mutagen.mp4 import MP4
media = File(sys.argv[1])
prefix = pathlib.Path(sys.argv[2])
payload = json.loads(prefix.with_suffix('.metadata.json').read_bytes())
if isinstance(media, MP4):
    ns = '----:org.music-migration.youtube:'
    assert set(media.tags) == {ns+'YT_ARCHIVE_JSON',ns+'YT_VIDEO_ID','covr'}, set(media.tags)
    embedded = media[ns+'YT_ARCHIVE_JSON'][0]
    vid = bytes(media[ns+'YT_VIDEO_ID'][0]).decode()
    cover = bytes(media['covr'][0])
else:
    import base64
    assert set(media.tags.keys()) == {'yt_archive_json','yt_video_id','metadata_block_picture'}, set(media.tags.keys())
    embedded = media['yt_archive_json'][0]
    vid = media['yt_video_id'][0]
    pic = Picture(base64.b64decode(media['metadata_block_picture'][0]))
    assert (pic.type, pic.width, pic.height) == (3, 32, 16)
    cover = pic.data
assert json.loads(embedded) == payload
assert vid == payload['youtube']['id'] == 'dQw4w9WgXcQ'
assert cover == prefix.with_suffix('.cover.png').read_bytes()
assert payload['artwork']['file'] == prefix.name+'.cover.png'
assert payload['playlist']['memberships'][0]['snippet']['position'] == 2
assert payload['playlist']['google_playlist']['snippet']['title'] == 'Playlist'
assert payload['youtube']['google_video']['statistics']['viewCount'] == '12'
assert payload['youtube']['yt_dlp']['description'] == 'line of text '*12000
assert payload['youtube']['yt_dlp']['formats'] == [{'format_id':'251','filesize':1234}]
assert 'probe-' not in json.dumps(payload)
`
			if out, err := exec.Command(python, "-c", verify, exported, filepath.Join(dir, id)).CombinedOutput(); err != nil {
				t.Fatalf("verify exported archive: %v: %s", err, out)
			}
		})
	}
}
