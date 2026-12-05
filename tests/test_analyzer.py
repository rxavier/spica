"""The analyzer pipeline: flatten, version checks, dedupe, storage and embedding.

The real extractor and the 83 MB Gaia models are not used here; the pipeline is
tested with a fake extractor output and a fake classifier. The chain itself is
exercised by the skipped test when SPICA_GAIA_MODELS points at a model directory.
"""

from __future__ import annotations

import json
import os
from pathlib import Path

import numpy as np
import pytest

from spica import features
from spica_analyzer import extractor
from spica_analyzer import pipeline
from spica_analyzer.gaia import Classifier, ModelsMissing

HIGH = [f"hl_test_{i}" for i in range(71)]
LOW = [f"ll_lowlevel_f{i:03d}" for i in range(377)]


def _doc(replay_gain=-7.5):
    return {
        "lowlevel": {f"f{i:03d}": float(i) for i in range(377)},
        "rhythm": {"bpm": 120.0},
        "metadata": {
            "audio_properties": {"length": 200.0, "replay_gain": replay_gain},
            "version": {"extractor": "music 1.0", "essentia": "2.1-beta2"},
        },
    }


class FakeGaia:
    def vector(self, doc, columns):
        return np.full(len(columns), 1.0 / len(columns), dtype=np.float32)


class FakeRanker:
    config = {"lowlevel_columns": LOW, "highlevel_columns": HIGH}

    def encode(self, highlevel, lowlevel, year):
        assert len(lowlevel) == len(LOW)
        return np.ones((1, 256), dtype=np.float32)


def _analyzer():
    return pipeline.Analyzer(binary=None, gaia=FakeGaia(), ranker=FakeRanker(),
                             model="model-1", high_columns=HIGH)


@pytest.fixture()
def store(tmp_path):
    conn = features.connect(tmp_path / "analysis.db", create=True)
    yield conn
    conn.close()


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
    assert len(feature.highlevel) == 71
    assert len(features.dimensions(store)) == 380     # 377 + bpm + length + gain
    stored = features.get(store, "t1")
    assert stored is not None and np.array_equal(stored.lowlevel, feature.lowlevel)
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
    assert np.array_equal(one.highlevel, two.highlevel)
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


MODELS = os.environ.get("SPICA_GAIA_MODELS")


def test_classifier_needs_the_eighteen_chains(tmp_path):
    with pytest.raises(ModelsMissing):
        Classifier(tmp_path)


@pytest.mark.skipif(not MODELS, reason="set SPICA_GAIA_MODELS to the svm_beta1 directory")
def test_real_chains_produce_71_probabilities():
    classifier = Classifier(MODELS)
    out = classifier.classify(_doc())
    assert len(out) == 18
    assert all(abs(sum(chain.values()) - 1.0) < 1e-6 for chain in out.values())
    assert sum(len(chain) for chain in out.values()) == 71


@pytest.mark.skipif(not MODELS, reason="set SPICA_GAIA_MODELS to the svm_beta1 directory")
def test_the_vectorised_chain_matches_the_reference_output():
    """The numpy kernel must reproduce the scalar reference exactly."""
    classifier = Classifier(MODELS)
    columns = [f"hl_{chain.name}_{label}"
               for chain in classifier.chains for label in chain.classes]
    fixture = json.loads(
        (Path(__file__).parent / "fixtures" / "gaia_synthetic.json").read_text())
    assert columns == fixture["columns"]
    vector = classifier.vector(_doc(), columns)
    assert np.max(np.abs(vector - np.array(fixture["vector"], dtype=np.float32))) < 1e-9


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
    prepared = worker._prepare_audio(source)
    assert prepared.name == "track.flac"
    assert prepared.read_bytes().startswith(b"fLaC")


def test_an_id3_tag_in_front_of_an_mp3_is_kept(tmp_path):
    from spica import worker

    source = tmp_path / "track"
    source.write_bytes(_id3(b"TAG" * 8) + b"\\xff\\xfb" + b"\\x00" * 64)
    prepared = worker._prepare_audio(source)
    assert prepared.name == "track.mp3"
    assert prepared.read_bytes().startswith(b"ID3")


def test_a_plain_file_is_named_by_its_magic(tmp_path):
    from spica import worker

    source = tmp_path / "track"
    source.write_bytes(b"fLaC" + b"\\x00" * 32)
    assert worker._prepare_audio(source).name == "track.flac"


def test_stripping_does_not_clobber_the_source_when_the_name_matches(tmp_path):
    from spica import worker

    source = tmp_path / "track.flac"
    source.write_bytes(_id3(b"TIT2" + b"x" * 20) + b"fLaC" + b"\x00" * 64)
    prepared = worker._prepare_audio(source, "flac")
    assert prepared != source
    assert prepared.read_bytes().startswith(b"fLaC")
