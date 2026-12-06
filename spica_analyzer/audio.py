"""Temp-file handling for the extractor: name it, strip a stray ID3 tag.

The Subsonic stream has no filename, so the extension is guessed from the index or
the magic bytes; a few FLACs carry an ID3v2 tag that crashes the extractor's metadata
reader, and the audio after it is a clean FLAC.
"""

from __future__ import annotations

from pathlib import Path


def id3_payload(path) -> tuple[int, bytes] | None:
    """(offset, next four bytes) after an ID3v2 tag, or None without one.

    Some FLAC files carry a stray ID3v2 tag. The extractor's metadata reader
    segfaults on them, and guessing by the ``ID3`` magic picks .mp3; the audio
    starts after the tag and is a clean FLAC.
    """
    try:
        with open(path, "rb") as fh:
            head = fh.read(10)
            if head[:3] != b"ID3":
                return None
            size = (head[6] << 21) | (head[7] << 14) | (head[8] << 7) | head[9]
            offset = 10 + size + (10 if head[5] & 0x10 else 0)
            fh.seek(offset)
            return offset, fh.read(4)
    except (OSError, IndexError):
        return None


def copy_from(source: Path, offset: int, target: Path) -> Path:
    with open(source, "rb") as src, open(target, "wb") as dst:
        src.seek(offset)
        while True:
            block = src.read(1 << 20)
            if not block:
                break
            dst.write(block)
    return target


def prepare_audio(path: Path, suffix: str = "") -> Path:
    """Name the temp file so the extractor can guess the demuxer.

    The stream has no filename, so the extension comes from the index or the magic
    bytes. A stray ID3v2 tag in front of a FLAC is stripped: keeping it makes the
    extractor crash in the metadata reader.
    """
    tagged = id3_payload(path)
    if tagged is not None:
        offset, magic = tagged
        stripped = {b"fLaC": ".flac", b"OggS": ".ogg"}.get(magic)
        if stripped and 0 < offset < path.stat().st_size:
            target = path.with_name("track" + stripped)
            if target == path:  # the index already guessed the right extension
                target = path.with_name("track.clean" + stripped)
            return copy_from(path, offset, target)
        # A normal ID3-tagged MP3: keep the tag and the .mp3 name.
        if not suffix:
            return path.rename(path.with_name("track.mp3"))
    ext = suffix or sniff_suffix(path)
    if ext:
        return path.rename(path.with_name("track." + ext.lstrip(".")))
    return path


def sniff_suffix(path) -> str:
    """A file extension from the magic bytes, for an index that has no suffix."""
    try:
        head = open(path, "rb").read(12)
    except OSError:
        return ""
    if head[:4] == b"fLaC":
        return ".flac"
    if head[:4] == b"OggS":
        return ".ogg"
    if head[:4] == b"RIFF" and head[8:12] == b"WAVE":
        return ".wav"
    if head[4:8] == b"ftyp":
        return ".m4a"
    if head[:3] == b"ID3" or (len(head) > 1 and head[0] == 0xFF and head[1] & 0xE0 == 0xE0):
        return ".mp3"
    if head[:4] == b"MAC ":
        return ".ape"
    if head[:4] == b"FORM":
        return ".aiff"
    if head[:4] == b"wvpk":
        return ".wv"
    return ""


