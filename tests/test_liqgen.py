"""What the admin form accepts has to survive the trip into the mixer's script.

A station's name is free text, and the generated spica.liq is one script for every
station: a single unescaped quote left the literal open, Liquidsoap refused the
file, and the container crash-looped with the whole radio off the air. These read
the rendered argument back as a literal, so a value that would break the script
fails here instead.
"""

from __future__ import annotations

from spica import config, liqgen


def _argument(line: str, key: str) -> str:
    """The text of one `key=` argument, up to its top-level comma."""
    start = line.index(f"{key}=") + len(key) + 1
    depth = 0
    in_string = False
    i = start
    while i < len(line):
        char = line[i]
        if in_string:
            if char == "\\":
                i += 2
                continue
            if char == '"':
                in_string = False
        elif char == '"':
            in_string = True
        elif char == "(":
            depth += 1
        elif char == ")":
            depth -= 1
        elif char == "," and depth == 0:
            return line[start:i]
        i += 1
    raise AssertionError(f"no argument for {key} in {line!r}")


def _read(expr: str) -> str:
    """Read a rendered literal back: `"a"`, or `("a" ^ "#{" ^ "b")`."""
    expr = expr.strip()
    if expr.startswith("(") and expr.endswith(")"):
        expr = expr[1:-1]
    out: list[str] = []
    for chunk in expr.split(" ^ "):
        assert chunk.startswith('"') and chunk.endswith('"'), chunk
        body = chunk[1:-1]
        i = 0
        while i < len(body):
            if body[i] == "\\":
                out.append({"n": "\n", '"': '"', "\\": "\\"}[body[i + 1]])
                i += 2
            else:
                out.append(body[i])
                i += 1
    return "".join(out)


def _source_line(stations: list[config.Station]) -> str:
    script = liqgen.render(stations, "secret")
    return next(line for line in script.splitlines() if line.startswith("  name="))


def test_a_name_with_quotes_renders_as_one_string(station):
    named = config.Station(
        id="example",
        name='A station that makes you go "ooohhh what a great song".',
    )
    line = _source_line([named])
    assert '\\"' in line
    assert _read(_argument(line, "name")) == named.name
    assert _read(_argument(line, "description")) == named.name + " - MP3 192k"


def test_a_backslash_and_a_newline_do_not_escape_the_literal(station):
    awkward = "C:\\music\nsecond line"
    named = config.Station(id="example", name=awkward)
    line = _source_line([named])
    assert _read(_argument(line, "name")) == awkward
    assert _read(_argument(line, "description")) == awkward + " - MP3 192k"


def test_interpolation_is_broken_out_of_the_literal(station):
    # `#{...}` opens string interpolation and cannot be backslash-escaped in 2.4,
    # so the literal has to be closed and reopened around it.
    named = config.Station(id="example", name="costs #{1 + 1}")
    line = _source_line([named])
    assert '^ "#{" ^' in line
    assert _read(_argument(line, "name")) == "costs #{1 + 1}"
    assert _read(_argument(line, "description")) == "costs #{1 + 1} - MP3 192k"


def test_the_station_name_is_escaped_too(station):
    named = config.Station(id="example", name='The "Good" Station')
    line = _source_line([named])
    assert _read(_argument(line, "name")) == 'The "Good" Station'
    assert _read(_argument(line, "description")) == 'The "Good" Station - MP3 192k'


def test_the_streams_run_at_the_library_rate(monkeypatch):
    # A 44.1 kHz library resampled to 48 costs CPU on every track and changes
    # nothing audible at 192 kbit/s. Opus is the one that has to stay at 48.
    monkeypatch.setattr(config, "STREAM_RATE", 44100)

    assert "ar=44100" in liqgen.encoder("mp3")
    assert "samplerate=44100" in liqgen.encoder("flac")
    assert "samplerate=48000" in liqgen.encoder("opus")


def test_a_rate_above_48_khz_comes_down_for_mp3(monkeypatch):
    # MPEG-1 Layer III stops at 48 kHz; FLAC can keep a hi-res library's own rate.
    monkeypatch.setattr(config, "STREAM_RATE", 96000)

    assert "ar=48000" in liqgen.encoder("mp3")
    assert "samplerate=96000" in liqgen.encoder("flac")


def test_mp3_uses_the_lower_cpu_ffmpeg_encoder(monkeypatch):
    monkeypatch.setattr(config, "STREAM_RATE", 44100)
    encoded = liqgen.encoder("mp3")

    assert encoded.startswith("%ffmpeg(")
    assert 'format="mp3"' in encoded
    assert 'codec="libmp3lame"' in encoded
    assert 'b="192k"' in encoded
    assert "ar=44100" in encoded
    assert "ac=2" in encoded
    assert "compression_level=5" in encoded


def test_stations_do_not_get_an_always_on_silent_clock(station):
    from dataclasses import replace

    gated = replace(station, always_pick=False)
    for st in (station, gated):
        script = liqgen.render([st], "secret")
        assert 'id="clock_' not in script
        assert f'output.dummy(id="stage_{st.id}", start=false' in script


def test_the_stamp_swallows_only_the_handoff_marker(station):
    script = liqgen.render([station], "secret")
    assert f'marker = "{station.handoff_file}"' in script
    assert "if not file.exists(marker) then" in script
    assert f"last_{station.id} := line" in script
    assert f'"live_line_{station.id}"' in script
    assert "try" in script  # queue poll is guarded against the file race


def test_main_refuses_to_default_the_source_password(tmp_path, monkeypatch, capsys):
    from spica import liqgen

    monkeypatch.setattr(liqgen.config, "STATE_DIR", tmp_path)
    monkeypatch.setattr(liqgen.config, "CONFIG_DIR", tmp_path)
    monkeypatch.setenv("ICECAST_SOURCE_PASSWORD", "")
    monkeypatch.setenv("SPICA_LIQ", str(tmp_path / "spica.liq"))

    code = liqgen.main()

    assert code == 2
    assert not (tmp_path / "spica.liq").exists()
    assert "ICECAST_SOURCE_PASSWORD" in capsys.readouterr().err


def test_write_honours_the_target_env_and_replaces_the_file(tmp_path, monkeypatch):
    from spica import liqgen

    station = config.Station(id="example", name="Example")
    target = tmp_path / "spica.liq"
    monkeypatch.setenv("SPICA_LIQ", str(target))

    written = liqgen.write([station], "source-password")

    assert written == target
    assert "source-password" in target.read_text(encoding="utf-8")
    assert not (tmp_path / "spica.liq.tmp").exists()


def test_a_station_description_and_tags_reach_icecast(station):
    named = config.Station(
        id="example",
        name="Example",
        tagline="Example radio",
        tags=("indie", "post-punk"),
    )
    script = liqgen.render([named], "secret")
    line = next(line for line in script.splitlines() if line.startswith("  name="))

    assert _read(_argument(line, "description")) == "Example radio"
    assert 'genre="indie, post-punk"' in script
    assert "public=false" in script


def test_a_station_without_tags_sends_no_genre(station):
    ruled = config.Station(id="example", name="Example", genres=("jazz",))

    assert "genre=" not in liqgen.render([ruled], "secret")


def test_a_station_without_genres_does_not_send_an_empty_one(station):
    plain = config.Station(id="example", name="Example")

    assert "genre=" not in liqgen.render([plain], "secret")
