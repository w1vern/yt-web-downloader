package ytdlp

import (
	"slices"
	"testing"
)

func TestArchiveMetadataDownload(t *testing.T) {
	opts := Options{URL: "https://www.youtube.com/playlist?list=PLexample", Mode: "audio", IsPlaylist: true, ArchiveMetadata: true, EmbedThumbnail: true, EmbedMetadata: true, TagPlaylist: true, TagURLDate: true}
	if err := opts.Validate(); err != nil {
		t.Fatal(err)
	}
	args := BuildCommands(opts, "", "")[0]
	for _, flag := range []string{"--write-info-json", "--no-write-playlist-metafiles", "--write-thumbnail"} {
		if !slices.Contains(args, flag) {
			t.Errorf("archive pass lacks %s: %v", flag, args)
		}
	}
	for _, flag := range []string{"--embed-metadata", "--parse-metadata", "--embed-thumbnail"} {
		if slices.Contains(args, flag) {
			t.Errorf("archive pass uses %s instead of the archive writer", flag)
		}
	}
	opts.IsPlaylist = false
	if opts.Validate() == nil {
		t.Error("accepted an archive export without playlist context")
	}
	opts.IsPlaylist = true
	for _, invalid := range []string{
		"https://notyoutube.example/playlist?list=PLexample",
		"https://www.youtube.com/channel/example?list=PLexample",
	} {
		opts.URL = invalid
		if opts.Validate() == nil {
			t.Errorf("accepted %s as a YouTube playlist", invalid)
		}
	}
}
