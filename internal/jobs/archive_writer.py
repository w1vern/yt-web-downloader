import base64
import io
import json
from pathlib import Path
import re
import subprocess
import sys
from urllib.parse import urlsplit, urlunsplit
import warnings


ARCHIVE_NS = '----:org.music-migration.youtube:'
PHOTO_EXT = {'JPEG': '.jpg', 'PNG': '.png', 'WEBP': '.webp', 'AVIF': '.avif', 'GIF': '.gif'}
YOUTUBE_HOSTS = {'youtube.com', 'www.youtube.com', 'music.youtube.com'}
PUBLIC_URL_FIELDS = {
    'webpage_url', 'original_url', 'channel_url', 'uploader_url',
    'playlist_webpage_url', 'thumbnail',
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
    if host in YOUTUBE_HOSTS and url.path in {'/watch', '/playlist'}:
        if re.fullmatch(r'(?:v|list)=[A-Za-z0-9_-]+', url.query):
            query = url.query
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


def prepare_artwork(path, prefix):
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
        if kind not in PHOTO_EXT:
            raise ArchiveError('Unsupported archive artwork format')
        image.load()
        width, height = image.size
        target = prefix.with_name(prefix.name + '.cover' + PHOTO_EXT[kind])
        artwork = dict(status='saved', file=target.name, format=kind, width=width, height=height)
        depth = {'1': 1, 'I;16': 16, 'I;16B': 16, 'I;16L': 16}.get(image.mode, len(image.getbands()) * 8)
        if kind in {'JPEG', 'PNG'}:
            return artwork, target, original, (original, kind, depth)
        if png_bytes is not None:
            return artwork, target, original, (png_bytes, 'PNG', depth)
        transparent = 'A' in image.getbands() or 'transparency' in image.info
        with image.convert('RGBA' if transparent else 'RGB') as converted, io.BytesIO() as png:
            converted.info.clear()
            converted.save(png, format='PNG')
            return artwork, target, original, (png.getvalue(), 'PNG', len(converted.getbands()) * 8)


def write_tags(path, encoded, video_id, artwork, picture):
    from mutagen import File as open_audio
    from mutagen.flac import Picture
    from mutagen.mp4 import MP4, MP4Cover, MP4FreeForm
    from mutagen.oggopus import OggOpus
    from mutagen.oggvorbis import OggVorbis

    audio = open_audio(path)
    if isinstance(audio, MP4):
        fields = {
            ARCHIVE_NS + 'YT_ARCHIVE_JSON': [MP4FreeForm(encoded)],
            ARCHIVE_NS + 'YT_VIDEO_ID': [MP4FreeForm(video_id.encode('ascii'))],
        }
        if picture is not None:
            data, kind, _ = picture
            fields['covr'] = [MP4Cover(data, MP4Cover.FORMAT_JPEG if kind == 'JPEG' else MP4Cover.FORMAT_PNG)]
    elif isinstance(audio, (OggOpus, OggVorbis)):
        fields = {'YT_ARCHIVE_JSON': [encoded.decode('utf-8')], 'YT_VIDEO_ID': [video_id]}
        if picture is not None:
            data, kind, depth = picture
            cover = Picture()
            cover.type = 3
            cover.mime = 'image/jpeg' if kind == 'JPEG' else 'image/png'
            cover.width, cover.height, cover.depth = artwork['width'], artwork['height'], depth
            cover.data = data
            fields['METADATA_BLOCK_PICTURE'] = [base64.b64encode(cover.write()).decode('ascii')]
    else:
        raise ArchiveError('Unsupported archive audio format')

    if audio.tags is None:
        audio.add_tags()
    else:
        audio.tags.clear()
    audio.tags.update(fields)
    audio.save()

    saved = open_audio(path).tags
    actual = dict(saved.items())
    if not isinstance(audio, MP4):
        actual = {key.upper(): values for key, values in actual.items()}
    if actual != fields:
        raise ArchiveError('Archive tags did not round-trip')


def main():
    media, infojson, thumbnail, output_prefix = sys.argv[1:]
    payload = json.load(sys.stdin.buffer)
    raw = json.loads(Path(infojson).read_bytes())
    prefix = Path(output_prefix)
    video_id = payload['youtube']['id']
    if not re.fullmatch(r'[A-Za-z0-9_-]{11}', video_id) or raw.get('id') != video_id or prefix.name != video_id:
        raise ArchiveError('Archive video ID mismatch')
    payload['youtube']['yt_dlp'] = public_media_info(raw)
    if thumbnail:
        artwork, target, original, picture = prepare_artwork(thumbnail, prefix)
    else:
        if (raw.get('thumbnail') or raw.get('thumbnails')
                or has_google_artwork(payload['youtube']['google_video'])
                or any(map(has_google_artwork, payload['playlist']['memberships']))):
            raise ArchiveError('Source advertises artwork, but none was provided')
        artwork = {'status': 'not_provided'}
        picture = None
    payload['artwork'] = artwork
    encoded = json.dumps(payload, ensure_ascii=False, separators=(',', ':'), allow_nan=False).encode('utf-8')
    write_tags(media, encoded, video_id, artwork, picture)
    if picture is not None:
        target.write_bytes(original)
    prefix.with_name(prefix.name + '.metadata.json').write_bytes(encoded)


if __name__ == '__main__':
    try:
        with warnings.catch_warnings():
            warnings.simplefilter('error')
            main()
    except ArchiveError as error:
        sys.exit(str(error))
    except Exception:
        sys.exit('Could not write archive metadata or artwork')
