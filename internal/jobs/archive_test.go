package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"yt-web-downloader/internal/ytapi"
	"yt-web-downloader/internal/ytdlp"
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
	for _, format := range []struct {
		mode, pass, ext, label                    string
		args                                      []string
		cover, standard, dates, archive, playlist bool
	}{
		{"audio", "audio", ".opus", "ogg", []string{"-f", "lavfi", "-i", "sine=duration=0.12", "-c:a", "libopus"}, true, true, false, true, false},
		{"audio", "audio", ".m4a", "m4a", []string{"-f", "lavfi", "-i", "sine=duration=0.12", "-c:a", "aac"}, false, false, true, false, false},
		{"audio", "audio", ".m4a", "m4a-playlist", []string{"-f", "lavfi", "-i", "sine=duration=0.12", "-c:a", "aac"}, false, false, false, true, true},
		{"video", "video", ".mkv", "video", []string{"-f", "lavfi", "-i", "color=c=blue:s=32x16:r=5:d=0.2", "-c:v", "mpeg4"}, false, false, false, false, true},
		{"merged", "av", ".mkv", "merged", []string{"-f", "lavfi", "-i", "color=c=blue:s=32x16:r=5:d=0.2", "-f", "lavfi", "-i", "sine=duration=0.12", "-c:v", "mpeg4", "-c:a", "aac"}, true, true, true, true, true},
		{"audio", "audio", ".opus", "cover-only", []string{"-f", "lavfi", "-i", "sine=duration=0.12", "-c:a", "libopus"}, true, false, false, false, false},
		{"audio", "audio", ".opus", "plain", []string{"-f", "lavfi", "-i", "sine=duration=0.12", "-c:a", "libopus"}, false, false, false, false, false},
	} {
		t.Run(format.label, func(t *testing.T) {
			dir, input := t.TempDir(), t.TempDir()
			id := "dQw4w9WgXcQ"
			name := "Ch - Example [" + id + "]" + format.ext
			opts := ytdlp.Options{Mode: format.mode, IsPlaylist: format.playlist || format.label == "ogg",
				EmbedThumbnail: format.cover, EmbedMetadata: format.standard, TagURLDate: format.dates,
				ArchiveMetadata: format.archive, TagPlaylist: format.playlist}
			source := filepath.Join(input, name)
			createArgs := append([]string{"-v", "error"}, format.args...)
			if format.label != "plain" {
				createArgs = append(createArgs, "-metadata", "title=Original player title")
			}
			createArgs = append(createArgs, source)
			if out, err := exec.Command("ffmpeg", createArgs...).CombinedOutput(); err != nil {
				t.Fatalf("generate fixture: %v: %s", err, out)
			}
			fingerprint := func(path string) []byte {
				t.Helper()
				out, err := exec.Command("ffmpeg", "-v", "error", "-i", path, "-map", "0:V?", "-map", "0:a?", "-c", "copy", "-f", "streamhash", "-hash", "sha256", "-").Output()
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
			if format.cover || format.archive || format.dates {
				info := `{"id":"` + id + `","upload_date":"20241103","title":"Source title","description":"` + strings.Repeat("line of text ", 12000) + `\n#;=\\","http_headers":{"Cookie":"probe-session"},"formats":[{"format_id":"251","url":"https://media.test/probe-signed-url","filesize":1234,"playlist_index":2}],"thumbnail":"https://i.ytimg.com/vi/test/hqdefault.jpg?probe-secret","playlist":"Private playlist","playlist_id":"PLfake","playlist_index":2,"n_entries":3,"original_url":"https://www.youtube.com/playlist?list=PLfake","webpage_url":"https://www.youtube.com/watch?v=` + id + `&list=PLfake&index=2"}`
				if err := os.WriteFile(filepath.Join(input, id+".info.json"), []byte(info), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			metadata := ytapi.Archive{
				Playlist:    json.RawMessage(`{"id":"PLfake","snippet":{"title":"Playlist"}}`),
				Memberships: map[string][]json.RawMessage{id: {json.RawMessage(`{"id":"item","snippet":{"position":2,"publishedAt":"2025-01-02T03:04:05Z"}}`)}},
				Videos:      map[string]json.RawMessage{id: json.RawMessage(`{"id":"dQw4w9WgXcQ","statistics":{"viewCount":"12"}}`)},
			}
			tracks, err := collectMediaTracks(input, format.pass, opts)
			if err != nil || len(tracks) != 1 {
				t.Fatalf("matching audio: %v, %v", tracks, err)
			}
			if err := finishMedia(ctx, dir, input, tracks, metadata, opts); err != nil {
				t.Fatal(err)
			}
			files, err := os.ReadDir(dir)
			if err != nil || len(files) != 1 {
				t.Fatalf("archive downloads: %v, %v", files, err)
			}
			extension := format.ext
			if extension == ".opus" {
				extension = ".ogg"
			}
			var exported string
			for _, file := range files {
				if filepath.Ext(file.Name()) == extension {
					exported = filepath.Join(dir, file.Name())
				}
			}
			if exported == "" || !bytes.Equal(before, fingerprint(exported)) {
				t.Fatal("export did not preserve encoded audio/video packets")
			}
			verify := `
import json, pathlib, subprocess, sys
from mutagen import File
from mutagen.flac import Picture
from mutagen.mp4 import MP4
path = pathlib.Path(sys.argv[1])
thumbnail, standard, dates, archived, playlist = (flag == 'true' for flag in sys.argv[3:])
image = pathlib.Path(sys.argv[2]).read_bytes()
if path.suffix == '.mkv':
    report = json.loads(subprocess.check_output(['ffprobe', '-v', 'error', '-show_format', '-show_streams', '-of', 'json', str(path)]))
    tags = {key.upper(): value for key, value in report['format']['tags'].items()}
    covers = [s for s in report['streams'] if s.get('disposition', {}).get('attached_pic') or s['codec_type'] == 'attachment']
    assert len(covers) == int(thumbnail), covers
    if thumbnail:
        assert covers[0]['tags']['filename'] == 'cover.png'
        cover = subprocess.check_output([
            'ffmpeg', '-v', 'error', '-i', str(path), '-map', '0:'+str(covers[0]['index']),
            '-c', 'copy', '-f', 'image2pipe', '-'
        ])
    else:
        cover = None
else:
    media = File(path)
    if isinstance(media, MP4):
        ns = '----:org.music-migration.youtube:'
        tags = {key.removeprefix(ns): bytes(values[0]).decode()
                for key, values in media.tags.items() if key.startswith(ns)}
        for key, name in (('©day', 'DATE'), ('©nam', 'TITLE'), ('purl', 'PURL'), ('©cmt', 'COMMENT')):
            if key in media.tags:
                tags[name] = media.tags[key][0]
        cover = bytes(media['covr'][0]) if 'covr' in media.tags else None
    else:
        import base64
        tags = {key.upper(): values[0] for key, values in (media.tags or {}).items()}
        if 'METADATA_BLOCK_PICTURE' in tags:
            pic = Picture(base64.b64decode(tags['METADATA_BLOCK_PICTURE']))
            assert (pic.type, pic.width, pic.height) == (3, 32, 16)
            cover = pic.data
        else:
            cover = None
assert ('YT_ARCHIVE_JSON' in tags) == archived
assert ('YT_PLAYLIST_JSON' in tags) == playlist
assert ('YT_VIDEO_ID' in tags) == (archived or playlist)
if archived or playlist:
    assert tags['YT_VIDEO_ID'] == 'dQw4w9WgXcQ'
if archived:
    details = json.loads(tags['YT_ARCHIVE_JSON'])
    assert details == {
        'id': 'dQw4w9WgXcQ',
        'title': 'Source title',
        'upload_date': '20241103',
        'description': 'line of text '*12000 + '\n#;=\\',
        'formats': [{'format_id': '251', 'filesize': 1234}],
        'thumbnail': 'https://i.ytimg.com/vi/test/hqdefault.jpg',
        'webpage_url': 'https://www.youtube.com/watch?v=dQw4w9WgXcQ',
    }, details.keys()
if playlist:
    assert json.loads(tags['YT_PLAYLIST_JSON']) == {
        'schema': 1,
        'youtube': {
            'id': 'dQw4w9WgXcQ',
            'url': 'https://www.youtube.com/watch?v=dQw4w9WgXcQ',
            'google_video': {'id': 'dQw4w9WgXcQ', 'statistics': {'viewCount': '12'}},
        },
        'playlist': {
            'google_playlist': {'id': 'PLfake', 'snippet': {'title': 'Playlist'}},
            'memberships': [{'id': 'item', 'snippet': {'position': 2, 'publishedAt': '2025-01-02T03:04:05Z'}}],
        },
    }
assert cover == (image if thumbnail else None)
assert tags.get('TITLE') == ('Original player title' if standard else None), tags.keys()
extra = {
    'URL': 'https://www.youtube.com/watch?v=dQw4w9WgXcQ',
    'DATE': '2024-11-03',
}
assert {key: tags[key] for key in extra if key in tags} == (extra if dates else {}), tags.keys()
assert not {'PURL', 'COMMENT', 'PLAYLIST_URL', 'PLAYLIST_DATE'}.intersection(tags), tags.keys()
`
			flags := []string{strconv.FormatBool(format.cover), strconv.FormatBool(format.standard), strconv.FormatBool(format.dates), strconv.FormatBool(format.archive), strconv.FormatBool(format.playlist)}
			if out, err := exec.Command(python, append([]string{"-c", verify, exported, thumbnail}, flags...)...).CombinedOutput(); err != nil {
				t.Fatalf("verify exported archive: %v: %s", err, out)
			}
		})
	}
}

func TestPlaylistArchiveSeparatePasses(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg")
	}
	python := "python3"
	if runtime.GOOS == "windows" {
		python = "python"
	}
	if err := exec.Command(python, "-c", "import mutagen, PIL").Run(); err != nil {
		t.Skip("requires Python, Mutagen and Pillow")
	}
	input, dest := t.TempDir(), t.TempDir()
	const id = "dQw4w9WgXcQ"
	opts := ytdlp.Options{Mode: "both", ArchiveMetadata: true}
	var tracks []mediaTrack
	for _, pass := range []struct {
		name, ext, source, codec string
	}{
		{"audio", ".opus", "sine=duration=0.1", "libopus"},
		{"video", ".mkv", "color=s=32x16:r=5:d=0.2", "mpeg4"},
	} {
		dir := filepath.Join(input, pass.name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		media := filepath.Join(dir, "Example ["+id+"]"+pass.ext)
		if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", pass.source, "-c", pass.codec, media).CombinedOutput(); err != nil {
			t.Fatalf("generate %s: %v: %s", pass.name, err, out)
		}
		raw := `{"id":"` + id + `","format_id":"` + pass.name + `"}`
		if err := os.WriteFile(filepath.Join(dir, id+".info.json"), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		collected, err := collectMediaTracks(dir, pass.name, opts)
		if err != nil || len(collected) != 1 {
			t.Fatalf("match %s: %v, %v", pass.name, collected, err)
		}
		tracks = append(tracks, collected...)
	}
	if err := finishMedia(t.Context(), dest, input, tracks, ytapi.Archive{}, opts); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(dest)
	if err != nil || len(files) != 2 {
		t.Fatalf("separate downloads: %v, %v", files, err)
	}
	for _, file := range files {
		verify := `
import json, pathlib, subprocess, sys
from mutagen.oggopus import OggOpus
path = pathlib.Path(sys.argv[1])
if path.suffix == '.mkv':
    tags = json.loads(subprocess.check_output([
        'ffprobe', '-v', 'error', '-show_entries', 'format_tags', '-of', 'json', str(path)
    ]))['format']['tags']
    tags = {key.upper(): value for key, value in tags.items()}
    expected = 'video'
else:
    assert path.suffix == '.ogg'
    tags = {key.upper(): values[0] for key, values in OggOpus(path).tags.items()}
    expected = 'audio'
assert tags['YT_VIDEO_ID'] == 'dQw4w9WgXcQ'
assert json.loads(tags['YT_ARCHIVE_JSON']) == {'id': 'dQw4w9WgXcQ', 'format_id': expected}
assert 'YT_PLAYLIST_JSON' not in tags
`
		if out, err := exec.Command(python, "-c", verify, filepath.Join(dest, file.Name())).CombinedOutput(); err != nil {
			t.Fatalf("separate metadata %s: %v: %s", file.Name(), err, out)
		}
	}
}
