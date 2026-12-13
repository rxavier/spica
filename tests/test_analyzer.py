"""The analyzer pipeline: flatten, version checks, dedupe, storage and embedding."""

from __future__ import annotations

from pathlib import Path

import numpy as np
import pytest

from spica import config, features, tags
from spica.queries import tags as tag_queries
from spica_analyzer import audio, extractor
from spica_analyzer import pipeline

LOW = [f"ll_lowlevel_f{i:03d}" for i in range(377)]


VECTORS = {"mfcc": 13, "gfcc": 13, "barkbands": 27, "erbbands": 40, "melbands": 40}


def _vector_block():
    return {group: {"mean": [float(i) for i in range(n)]}
            for group, n in VECTORS.items()}


def _doc(replay_gain=-7.5):
    return {
        "lowlevel": {**{f"f{i:03d}": float(i) for i in range(377)},
                     **_vector_block()},
        "rhythm": {"bpm": 120.0},
        "metadata": {
            "audio_properties": {"length": 200.0, "replay_gain": replay_gain},
            "version": {"extractor": "music 1.0", "essentia": "2.1-beta2"},
        },
    }


class FakeRanker:
    config = {"lowlevel_columns": LOW,
              "vector_columns": extractor.vector_names()}

    def encode(self, lowlevel, year, vectors=None):
        assert len(lowlevel) == len(LOW)
        assert vectors is not None and len(vectors) == len(extractor.vector_names())
        return np.ones((1, 256), dtype=np.float32)


class FakeTagger:
    vector_columns = []

    def score_low(self, lowlevel, dims, vectors=None, vector_dims=None):
        return np.full((1, 9), 0.5, dtype=np.float32)


def _analyzer():
    return pipeline.Analyzer(binary=None, ranker=FakeRanker(),
                             tagger=FakeTagger(), model="model-1",
                             tagger_version=tags.current_version())


@pytest.fixture(autouse=True)
def installed_tagger(tmp_path, monkeypatch):
    directory = tmp_path / "tagger"
    directory.mkdir()
    (directory / "config.json").write_text("{}")
    (directory / "model.safetensors").write_bytes(b"weights")
    monkeypatch.setattr(config, "TAGGER_DIR", directory)
    return directory


@pytest.fixture()
def store(tmp_path):
    conn = features.connect(tmp_path / "analysis.db", create=True)
    yield conn
    conn.close()


def test_analysis_keeps_the_raw_dump(tmp_path, monkeypatch):
    monkeypatch.setattr(config, "EXTRACT_DIR", tmp_path / "extract")
    conn = features.connect(tmp_path / "analysis.db", create=True)
    analyzer = _analyzer()
    source = tmp_path / "track.flac"
    source.write_bytes(b"audio")

    class Extractor:
        @staticmethod
        def run(binary, audio, output):
            return _doc()

    monkeypatch.setattr(pipeline.extractor_module, "run", Extractor.run)
    monkeypatch.setattr(pipeline, "file_md5", lambda path: "deadbeef")
    analyzer.analyze(conn, {"id": "t1", "year": 1998}, source)
    dump = tmp_path / "extract" / "de" / "deadbeef.json.gz"
    assert dump.is_file()
    import gzip, json
    with gzip.open(dump, "rt", encoding="utf-8") as fh:
        assert json.load(fh)["rhythm"]["bpm"] == 120.0
    # a second analysis of the same audio must not rewrite it
    before = dump.stat().st_mtime_ns
    analyzer.analyze(conn, {"id": "t2", "year": 1998}, source)
    assert dump.stat().st_mtime_ns == before


def test_flatten_keeps_scalars_under_model_names():
    names, values = extractor.flatten({
        "lowlevel": {"barkbands_crest": {"dmean": 1.5}},
        "rhythm": {"bpm": 120.0},
        "tag": "not a number",
        "flag": True,
        "vector": [1.0, 2.0],
    })
    assert names == ["ll_lowlevel_barkbands_crest_dmean", "ll_rhythm_bpm"]
    assert np.array_equal(values, np.array([1.5, 120.0], dtype=np.float32))


def test_version_is_checked():
    extractor.check_version(_doc())
    bad = _doc()
    bad["metadata"]["version"]["extractor"] = "music 1.1"
    with pytest.raises(extractor.ExtractorError):
        extractor.check_version(bad)
    bad = _doc()
    bad["metadata"]["version"]["essentia"] = "2.0"
    with pytest.raises(extractor.ExtractorError):
        extractor.check_version(bad)


def test_run_marks_silent_audio(tmp_path, monkeypatch):
    class Proc:
        returncode = 5
        stdout = b""
        stderr = b"ERROR: File looks like a completely silent file... Aborting..."

    monkeypatch.setattr(extractor.subprocess, "run", lambda *args, **kwargs: Proc())
    with pytest.raises(extractor.SilentAudioError):
        extractor.run("extractor", tmp_path / "a.flac", tmp_path / "out.json")


def test_md5_and_replay_gain_are_read_from_the_output():
    doc = _doc()
    doc["metadata"]["audio_properties"]["md5_encoded"] = "abc123"
    assert extractor.audio_md5(doc) == "abc123"
    assert extractor.replay_gain(doc) == -7.5
    doc["metadata"]["audio_properties"]["replay_gain"] = None
    assert extractor.replay_gain(doc) is None


class VectorTagger(FakeTagger):
    vector_columns = ["mfcc_00"]

    def __init__(self):
        self.seen = None

    def score_low(self, lowlevel, dims, vectors=None, vector_dims=None):
        self.seen = (np.asarray(vectors), list(vector_dims or ()))
        return np.full((1, 9), 0.5, dtype=np.float32)


def test_analyze_hands_the_raw_vector_block_to_the_tagger(store, tmp_path, monkeypatch):
    audio = tmp_path / "a.bin"
    audio.write_bytes(b"one track")
    monkeypatch.setattr(extractor, "run", lambda *args, **kwargs: _doc())
    fake = VectorTagger()
    analyzer = pipeline.Analyzer(binary=None, ranker=FakeRanker(), tagger=fake,
                                 model="model-1", tagger_version="v1")
    analyzer.analyze(store, {"id": "t1", "year": 1999}, audio)
    vectors, dims = fake.seen
    assert dims == extractor.vector_names()
    assert len(vectors) == len(extractor.vector_names())
    assert float(vectors[0]) == 0.0  # mfcc_00 is the first stored vector value


def test_year_prefers_the_musicbrainz_first_release():
    assert pipeline.year_for({"year": 1999}) == 1999
    assert pipeline.year_for({"year": 1999, "mbz_year": 1990}) == 1990
    assert pipeline.year_for({"year": 1999, "mbz_year": 0}) == 1999
    assert pipeline.year_for({"year": 0}) == 0


def test_analyze_saves_features_and_embedding(store, tmp_path, monkeypatch):
    audio = tmp_path / "a.bin"
    audio.write_bytes(b"one track")
    monkeypatch.setattr(extractor, "run", lambda *args, **kwargs: _doc())
    feature = _analyzer().analyze(store, {"id": "t1", "year": 1999}, audio)
    assert feature.track_id == "t1" and feature.year == 1999
    assert feature.replay_gain == -7.5
    assert np.array_equal(feature.lowlevel[:377], np.arange(377, dtype=np.float32))
    assert len(feature.lowlevel) == 380
    assert len(features.dimensions(store)) == 380     # 377 + bpm + length + gain
    stored = features.get(store, "t1")
    assert stored is not None and np.array_equal(stored.lowlevel, feature.lowlevel)
    from spica import tags
    assert np.allclose(tag_queries.for_track(store, "t1", tags.current_version()), 0.5)
    embeddings = features.embeddings(store, "model-1")
    assert embeddings.ids == ("t1",)
    assert embeddings.vectors.shape == (1, 256)


def test_analyze_reuses_features_for_the_same_audio(store, tmp_path, monkeypatch):
    first = tmp_path / "a.bin"
    second = tmp_path / "b.bin"
    first.write_bytes(b"identical bytes")
    second.write_bytes(b"identical bytes")
    calls = []

    def run(*args, **kwargs):
        calls.append(args)
        return _doc()

    monkeypatch.setattr(extractor, "run", run)
    analyzer = _analyzer()
    one = analyzer.analyze(store, {"id": "t1", "year": 1999}, first)
    two = analyzer.analyze(store, {"id": "t2", "year": 2004}, second)
    assert len(calls) == 1, "the second track must not be extracted again"
    assert two.year == 2004
    assert np.array_equal(one.lowlevel, two.lowlevel)
    assert features.get(store, "t2").replay_gain == -7.5


def test_embed_pending_fills_a_changed_model(store, tmp_path, monkeypatch):
    audio = tmp_path / "a.bin"
    audio.write_bytes(b"one track")
    monkeypatch.setattr(extractor, "run", lambda *args, **kwargs: _doc())
    analyzer = _analyzer()
    analyzer.analyze(store, {"id": "t1", "year": 1999}, audio)
    features.save_embedding(store, "t1", np.zeros(256, np.float16), "old", 1999)
    assert len(features.embedding_todo(store, "model-1")) == 1
    assert analyzer.embed_pending(store) == 1
    assert features.embedding_todo(store, "model-1") == []
    assert analyzer.embed_pending(store) == 0


def _id3(seed: bytes) -> bytes:
    size = len(seed)
    header = b"ID3\x04\x00\x00" + bytes([
        (size >> 21) & 0x7F, (size >> 14) & 0x7F,
        (size >> 7) & 0x7F, size & 0x7F])
    return header + seed


def test_an_id3_tag_in_front_of_a_flac_is_stripped(tmp_path):
    from spica import worker

    tag = _id3(b"TIT2" + b"x" * 40)
    source = tmp_path / "track"
    source.write_bytes(tag + b"fLaC" + b"\\x00" * 64)
    prepared = audio.prepare_audio(source)
    assert prepared.name == "track.flac"
    assert prepared.read_bytes().startswith(b"fLaC")


def test_an_id3_tag_in_front_of_an_mp3_is_kept(tmp_path):
    from spica import worker

    source = tmp_path / "track"
    source.write_bytes(_id3(b"TAG" * 8) + b"\\xff\\xfb" + b"\\x00" * 64)
    prepared = audio.prepare_audio(source)
    assert prepared.name == "track.mp3"
    assert prepared.read_bytes().startswith(b"ID3")


def test_a_plain_file_is_named_by_its_magic(tmp_path):
    from spica import worker

    source = tmp_path / "track"
    source.write_bytes(b"fLaC" + b"\\x00" * 32)
    assert audio.prepare_audio(source).name == "track.flac"


def test_stripping_does_not_clobber_the_source_when_the_name_matches(tmp_path):
    from spica import worker

    source = tmp_path / "track.flac"
    source.write_bytes(_id3(b"TIT2" + b"x" * 20) + b"fLaC" + b"\x00" * 64)
    prepared = audio.prepare_audio(source, "flac")
    assert prepared != source
    assert prepared.read_bytes().startswith(b"fLaC")


def test_the_extractor_is_only_available_where_one_can_be_obtained(monkeypatch):
    monkeypatch.setattr(extractor.platform, "machine", lambda: "aarch64")
    assert extractor.available() is False
    assert extractor.available(bundled="/nonexistent") is False
    assert extractor.available(override="/nonexistent") is False
    assert extractor.available(override=__file__) is True
    assert extractor.available(bundled=__file__) is True


def test_a_missing_override_reports_the_path(monkeypatch):
    from spica import config
    from spica.worker_jobs import analysis

    monkeypatch.setattr(config, "EXTRACTOR_BINARY", "/does/not/exist/extractor")
    with pytest.raises(extractor.ExtractorError, match="SPICA_EXTRACTOR"):
        analysis.run_analysis(None, 1, log=lambda *a: None)
