import base64
import io
import json
from pathlib import Path
import re
import subprocess
import sys
import tempfile
from urllib.parse import urlsplit, urlunsplit
import warnings


ARCHIVE_NS = '----:org.music-migration.youtube:'
ARTWORK_FORMATS = {'JPEG', 'PNG', 'WEBP', 'AVIF', 'GIF'}
YOUTUBE_HOSTS = {'youtube.com', 'www.youtube.com', 'm.youtube.com', 'music.youtube.com'}
PUBLIC_URL_FIELDS = {
    'webpage_url', 'original_url', 'channel_url', 'uploader_url',
    'thumbnail',
}
PRIVATE_FIELDS = {
    'http_headers', 'cookies', 'cookie', 'authorization', 'fragments', 'hls_aes',
    'filepath', 'filename', '_filename', 'paths', 'directory', 'outtmpl',
    'decryption_key', 'po_token', 'token', 'password', 'username', 'credentials',
}


class ArchiveError(Exception):
    pass


def descriptive_url(value):
    if not isinstance(value, str):
        return None
    try:
        url = urlsplit(value)
        host = url.hostname
    except ValueError:
        return None
    if (url.scheme not in {'https', 'http'} or not host
            or url.username is not None or url.password is not None
            or host == 'googlevideo.com' or host.endswith('.googlevideo.com')):
        return None
    query = ''
    if host in YOUTUBE_HOSTS:
        if url.path.rstrip('/') in {'/playlist', '/embed/videoseries'}:
            return None
        if url.path == '/watch':
            key = 'v'
        else:
            key = None
        if key and (match := re.search(rf'(?:^|&)({key}=[A-Za-z0-9_-]+)(?:&|$)', url.query)):
            query = match[1]
    return urlunsplit((url.scheme, host, url.path, query, ''))


def public_media_info(value, context=None):
    if isinstance(value, list):
        return [public_media_info(item, context) for item in value]
    if not isinstance(value, dict):
        return value
    cleaned = {}
    for key, item in value.items():
        name = key.lower()
        if name in PRIVATE_FIELDS or name.startswith('__'):
            continue
        if name in {'playlist', 'n_entries'} or name.startswith('playlist_'):
            continue
        if name in PUBLIC_URL_FIELDS or (name == 'url' and context == 'thumbnails'):
            if url := descriptive_url(item):
                cleaned[key] = url
        elif name != 'url' and not name.endswith(
            ('_url', '_token', '_headers', '_cookies', '_password', '_path', '_filename', '_filepath')
        ):
            cleaned[key] = public_media_info(item, name)
    return cleaned


def has_google_artwork(resource):
    return bool((resource or {}).get('snippet', {}).get('thumbnails'))


def prepare_artwork(path):
    from PIL import Image, UnidentifiedImageError

    source = Path(path)
    original = source.read_bytes()
    png_bytes = None
    try:
        image = Image.open(io.BytesIO(original))
        kind = image.format
    except UnidentifiedImageError:
        if source.suffix.lower() != '.avif' or original[4:12] not in {b'ftypavif', b'ftypavis'}:
            raise
        # Bookworm's Pillow lacks an AVIF decoder; ffmpeg is already installed.
        png_bytes = subprocess.run(
            ['ffmpeg', '-v', 'error', '-nostdin', '-i', str(source), '-frames:v', '1', '-c:v', 'png', '-f', 'image2pipe', '-'],
            check=True, capture_output=True, timeout=30,
        ).stdout
        image = Image.open(io.BytesIO(png_bytes))
        kind = 'AVIF'
    with image:
        if kind not in ARTWORK_FORMATS:
            raise ArchiveError('Unsupported artwork format')
        image.load()
        width, height = image.size
        depth = {'1': 1, 'I;16': 16, 'I;16B': 16, 'I;16L': 16}.get(image.mode, len(image.getbands()) * 8)
        if kind in {'JPEG', 'PNG'}:
            return original, kind, width, height, depth
        if png_bytes is not None:
            return png_bytes, 'PNG', width, height, depth
        transparent = 'A' in image.getbands() or 'transparency' in image.info
        with image.convert('RGBA' if transparent else 'RGB') as converted, io.BytesIO() as png:
            converted.info.clear()
            converted.save(png, format='PNG')
            return png.getvalue(), 'PNG', width, height, len(converted.getbands()) * 8


def optional_tags(options, raw, payload):
    fields = {}
    if options.get('tag_url_date'):
        fields['URL'] = payload['youtube']['url']
        date = raw.get('upload_date')
        if isinstance(date, str) and (match := re.fullmatch(r'([0-9]{4})([0-9]{2})([0-9]{2})', date)):
            fields['DATE'] = '-'.join(match.groups())
    return fields


def ffmetadata_escape(value):
    return re.sub(r'([\\=;#\n])', r'\\\1', value)


def probe_mkv(path, *args):
    return json.loads(subprocess.run(
        ['ffprobe', '-v', 'error', *args, '-of', 'json', str(path)],
        check=True, capture_output=True, timeout=30,
    ).stdout)


def write_mkv_tags(path, fields, picture, embed_metadata):
    with tempfile.TemporaryDirectory(dir=path.parent) as tmp:
        work = Path(tmp)
        metadata = work / 'tags.ffmeta'
        with metadata.open('w', encoding='utf-8', newline='\n') as file:
            file.write(';FFMETADATA1\n')
            for key, value in fields.items():
                file.write(f'{ffmetadata_escape(key)}={ffmetadata_escape(value)}\n')

        result = work / 'output.mkv'
        command = [
            'ffmpeg', '-v', 'error', '-nostdin', '-i', str(path),
            '-f', 'ffmetadata', '-i', str(metadata),
            '-map', '0', '-c', 'copy', '-map_chapters', '0', '-map_metadata', '1',
        ]
        attachment_count = 0
        if not embed_metadata or picture is not None:
            attached = probe_mkv(path, '-select_streams', 't', '-show_entries', 'stream=index')
            attachment_count = len(attached.get('streams', []))
        if embed_metadata:
            # FFmpeg takes the first value for each key, so requested tags win.
            command += ['-map_metadata', '0']
        else:
            command += ['-map_metadata:s', '-1']
            # Existing attachment streams still need their filename and MIME type.
            for index in range(attachment_count):
                command += [f'-map_metadata:s:t:{index}', f'0:s:t:{index}']
        if picture is not None:
            data, kind, _, _, _ = picture
            cover = work / ('cover.jpg' if kind == 'JPEG' else 'cover.png')
            cover.write_bytes(data)
            stream = f'-metadata:s:t:{attachment_count}'
            mime = 'image/jpeg' if kind == 'JPEG' else 'image/png'
            command += ['-attach', str(cover), stream, f'filename={cover.name}', stream, f'mimetype={mime}']
        subprocess.run([*command, str(result)], check=True, capture_output=True)

        saved = probe_mkv(result, '-show_entries', 'format_tags')['format'].get('tags', {})
        if any(saved.get(key) != value for key, value in fields.items()):
            raise ArchiveError('Archive tags did not round-trip')
        result.replace(path)


def write_audio_tags(path, fields, picture, embed_metadata):
    from mutagen import File as open_audio
    from mutagen.flac import Picture
    from mutagen.mp4 import MP4, MP4Cover, MP4FreeForm
    from mutagen.oggopus import OggOpus
    from mutagen.oggvorbis import OggVorbis

    audio = open_audio(path)
    if isinstance(audio, MP4):
        fields = {
            ('\xa9day' if key == 'DATE' else ARCHIVE_NS + key):
            [value if key == 'DATE' else MP4FreeForm(value.encode('utf-8'))]
            for key, value in fields.items()
        }
        cover_key = 'covr'
        if picture is not None:
            data, kind, _, _, _ = picture
            fields['covr'] = [MP4Cover(data, MP4Cover.FORMAT_JPEG if kind == 'JPEG' else MP4Cover.FORMAT_PNG)]
    elif isinstance(audio, (OggOpus, OggVorbis)):
        fields = {key: [value] for key, value in fields.items()}
        cover_key = 'METADATA_BLOCK_PICTURE'
        if picture is not None:
            data, kind, width, height, depth = picture
            cover = Picture()
            cover.type = 3
            cover.mime = 'image/jpeg' if kind == 'JPEG' else 'image/png'
            cover.width, cover.height, cover.depth = width, height, depth
            cover.data = data
            fields['METADATA_BLOCK_PICTURE'] = [base64.b64encode(cover.write()).decode('ascii')]
    else:
        raise ArchiveError('Unsupported archive audio format')

    if audio.tags is None:
        audio.add_tags()
    elif not embed_metadata:
        audio.tags.clear()
    elif picture is None and cover_key in audio.tags:
        del audio.tags[cover_key]
    audio.tags.update(fields)
    audio.save()

    saved = open_audio(path).tags
    actual = dict(saved.items()) if saved is not None else {}
    if not isinstance(audio, MP4):
        actual = {key.upper(): values for key, values in actual.items()}
    if any(actual.get(key) != value for key, value in fields.items()):
        raise ArchiveError('Archive tags did not round-trip')


def main():
    media, infojson, thumbnail, options_json = sys.argv[1:]
    options = json.loads(options_json)
    payload = json.load(sys.stdin.buffer)
    youtube = payload['youtube']
    video_id = youtube['id']
    raw = json.loads(Path(infojson).read_bytes()) if infojson else {}
    if (not isinstance(video_id, str) or not re.fullmatch(r'[A-Za-z0-9_-]{11}', video_id)
            or (infojson and raw.get('id') != video_id)):
        raise ArchiveError('Archive video ID mismatch')

    tag_playlist = options.get('tag_playlist')
    archive_metadata = options.get('archive_metadata')

    picture = None
    if options.get('embed_thumbnail'):
        if thumbnail and Path(thumbnail).is_file():
            picture = prepare_artwork(thumbnail)
        elif (raw.get('thumbnail') or raw.get('thumbnails')
              or has_google_artwork(youtube.get('google_video'))
              or any(map(has_google_artwork, (payload.get('playlist') or {}).get('memberships') or []))):
            raise ArchiveError('Source advertises artwork, but none was provided')

    fields = optional_tags(options, raw, payload)
    if archive_metadata and infojson:
        fields['YT_ARCHIVE_JSON'] = json.dumps(public_media_info(raw), ensure_ascii=False, separators=(',', ':'), allow_nan=False)
    if tag_playlist:
        fields['YT_PLAYLIST_JSON'] = json.dumps(payload, ensure_ascii=False, separators=(',', ':'), allow_nan=False)
    if archive_metadata or tag_playlist:
        fields['YT_VIDEO_ID'] = video_id
    path = Path(media)
    if path.suffix.lower() == '.mkv':
        write_mkv_tags(path, fields, picture, options.get('embed_metadata'))
    else:
        write_audio_tags(path, fields, picture, options.get('embed_metadata'))


if __name__ == '__main__':
    try:
        with warnings.catch_warnings():
            warnings.simplefilter('error')
            main()
    except ArchiveError as error:
        sys.exit(str(error))
    except Exception:
        sys.exit('Could not write archive metadata or artwork')
