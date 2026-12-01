package ytdlp

import (
	"slices"
	"testing"
)

func TestArchiveMetadataDownload(t *testing.T) {
	opts := Options{URL: "https://www.youtube.com/playlist?list=PLexample", IsPlaylist: true, ArchiveMetadata: true, EmbedThumbnail: true, EmbedMetadata: true, TagPlaylist: true, TagURLDate: true, VideoRes: "best"}
	for _, mode := range []string{"audio", "video", "both", "merged"} {
		t.Run(mode, func(t *testing.T) {
			opts.Mode = mode
			if err := opts.Validate(); err != nil {
				t.Fatal(err)
			}
			commands := BuildCommands(opts, "", "")
			want := 1
			if mode == "both" {
				want = 2
			}
			if len(commands) != want {
				t.Fatalf("got %d passes, want %d", len(commands), want)
			}
			for _, args := range commands {
				for _, flag := range []string{"--write-info-json", "--no-embed-info-json", "--no-write-playlist-metafiles", "--write-thumbnail", "--embed-metadata"} {
					if !slices.Contains(args, flag) {
						t.Errorf("archive pass lacks %s: %v", flag, args)
					}
				}
				for _, flag := range []string{"--parse-metadata", "--embed-thumbnail"} {
					if slices.Contains(args, flag) {
						t.Errorf("archive pass uses %s instead of the archive writer", flag)
					}
				}
				if !slices.Contains(args, "Metadata+ffmpeg_o:-metadata date= -metadata purl= -metadata comment=") {
					t.Error("yt-dlp standard metadata would bypass the independent URL/date switch")
				}
			}
		})
	}
	opts.Mode = "audio"
	opts.EmbedMetadata = false
	if slices.Contains(BuildCommands(opts, "", "")[0], "--embed-metadata") {
		t.Error("URL/date options unexpectedly enabled standard tags")
	}
	opts.URL = "https://youtu.be/dQw4w9WgXcQ"
	opts.IsPlaylist = false
	opts.TagPlaylist = false
	opts.EmbedThumbnail = false
	if err := opts.Validate(); err != nil {
		t.Fatalf("rejected single-video archive: %v", err)
	}
	args := BuildCommands(opts, "", "")[0]
	if !slices.Contains(args, "--write-info-json") || !slices.Contains(args, "--no-playlist") {
		t.Errorf("single-video archive must collect raw metadata outside playlist context: %v", args)
	}
	if slices.Contains(args, "--write-thumbnail") {
		t.Error("archive alone must not download an image")
	}
	opts.TagPlaylist = true
	if opts.Validate() == nil {
		t.Error("accepted playlist metadata with no playlist")
	}
	opts.URL = "https://notyoutube.example/playlist?list=PLexample"
	opts.IsPlaylist = true
	if opts.Validate() == nil {
		t.Error("accepted Google playlist metadata for a non-YouTube URL")
	}
}
