"""The query layer: shared SQL fragments and the track lookups built on them."""

from __future__ import annotations

from pathlib import Path

from spica import db, navidrome
from spica.queries import enrichment, index as index_queries, jobs, labels, tracks
from tests.factories import insert_track


def test_sql_lives_only_in_the_query_modules():
    root = Path(__file__).resolve().parent.parent / "spica"
    offenders = []
    for path in root.rglob("*.py"):
        if "queries" in path.relative_to(root).parts:
            continue
        text = path.read_text(encoding="utf-8")
        for marker in (".execute(", ".executemany(", ".executescript("):
            if marker in text:
                offenders.append(f"{path.relative_to(root)}{marker}")
    assert not offenders, f"SQL outside spica/queries: {offenders}"


def test_artist_expr_follows_the_alias():
    assert db.artist_expr() == "COALESCE(NULLIF(album_artist, ''), artist)"
    assert db.artist_expr("t") == "COALESCE(NULLIF(t.album_artist, ''), t.artist)"


def test_where_in_handles_an_empty_list():
    assert db.where_in("id", []) == ("0", [])
    sql, args = db.where_in("id", ["a", "b"])
    assert sql == "id IN (?, ?)"
    assert args == ["a", "b"]


def test_coverage_shape_and_empty_library():
    assert db.coverage(1, 2) == {
        "known": 1, "total": 2, "remaining": 1, "percent": 50.0,
    }
    assert db.coverage(0, 0)["percent"] == 0.0


def test_track_lookups(tmp_path):
    conn = navidrome.connect(tmp_path / "index.db")
    with conn:
        insert_track(
            conn, id="a", uri="http://navidrome/a.flac", title="A",
            artist="Band", album="Record",
        )

    assert tracks.track_by_id(conn, "a")["title"] == "A"
    assert tracks.track_by_id(conn, "") is None
    assert [row["id"] for row in tracks.tracks_by_ids(conn, ["a", ""])] == ["a"]
    assert tracks.tracks_by_ids(conn, []) == []
    assert tracks.library_size(conn) == 1
    assert tracks.album_name(conn, "missing") == ""


def test_label_queries_relabel_and_delete(tmp_path):
    conn = navidrome.connect(tmp_path / "index.db")
    with conn:
        insert_track(
            conn, id="a", uri="http://navidrome/a.flac", title="A", artist="Band",
        )
        labels.insert(conn, [("a", "Nu Disco")], "tag")

    assert labels.by_track(conn) == {"a": ["Nu Disco"]}

    with conn:
        labels.relabel(conn, "Electronic", "Nu Disco")
    assert labels.by_track(conn) == {"a": ["Electronic"]}

    with conn:
        labels.delete_for_tracks(conn, ["a"], "electronic")
    assert labels.by_track(conn) == {}


def test_job_lifecycle(tmp_path):
    conn = navidrome.connect(tmp_path / "index.db")
    with conn:
        job_id = jobs.insert(conn, "refresh", 0)

    assert jobs.pending(conn, "refresh")["id"] == job_id
    with conn:
        claimed = jobs.claim(conn, 1)
    assert (claimed["id"], claimed["status"]) == (job_id, "running")
    with conn:
        jobs.finish(conn, job_id, 2, "{}")
    assert jobs.get(conn, job_id)["status"] == "done"
    assert jobs.recent(conn, 1)[0]["id"] == job_id


def test_enrichment_caches_roundtrip(tmp_path):
    conn = navidrome.connect(tmp_path / "index.db")
    with conn:
        enrichment.remember_mbid(conn, "Band", "mbid-1", "navidrome", 1)
        enrichment.replace_popularity(
            conn, [("a", 10, 1, "listenbrainz", 3)]
        )

    assert enrichment.cached_mbid(conn, "Band") == "mbid-1"
    assert enrichment.popularity(conn)[0]["playcount"] == 10


def test_coverage_counts_only_listenbrainz_popularity(tmp_path):
    conn = navidrome.connect(tmp_path / "index.db")
    with conn:
        insert_track(
            conn, id="a", uri="http://navidrome/a.flac", title="A",
            artist="Guest", album_artist="Band",
        )
        insert_track(
            conn, id="b", uri="http://navidrome/b.flac", title="B", artist="Band",
        )
        insert_track(
            conn, id="c", uri="", title="C", artist="Unplayable",
        )
        enrichment.replace_popularity(
            conn, [("a", 10, 1, "listenbrainz", 3), ("b", 20, 2, "other", 3),
                   ("c", 30, 3, "listenbrainz", 3)]
        )

    counts = jobs.coverage_counts(conn)
    assert counts["total"] == 2
    assert counts["popularity_known"] == 1, "only ListenBrainz is a popularity source"


def test_jobs_coverage_is_counted_once_per_few_seconds(tmp_path, monkeypatch):
    from spica import jobs

    conn = navidrome.connect(tmp_path / "index.db")
    calls: list[int] = []
    real = jobs.job_queries.coverage_counts
    monkeypatch.setattr(
        jobs.job_queries, "coverage_counts",
        lambda c: calls.append(1) or real(c),
    )
    monkeypatch.setattr(jobs, "_coverage_cache", None)

    first = jobs.coverage(conn)
    first["analysis"] = {"added": True}
    second = jobs.coverage(conn)

    assert len(calls) == 1
    assert "analysis" not in second, "the caller's additions do not enter the cache"


def test_open_store_is_optional_and_creates_when_asked(tmp_path):
    path = tmp_path / "optional.db"
    assert db.open_store(path) is None
    assert db.open_store(path, readonly=True) is None

    ensured: list[int] = []
    conn = db.open_store(path, create=True, ensure=lambda c: ensured.append(1))
    assert conn is not None
    assert ensured == [1]
    assert path.exists()
    conn.close()


def test_open_store_migrates_each_file_once_per_process(tmp_path):
    from spica import db as db_mod

    path = tmp_path / "once.db"
    calls: list[int] = []
    for _ in range(2):
        conn = db_mod.open_store(path, create=True, ensure=lambda c: calls.append(1))
        conn.close()
    assert calls == [1]

    path.unlink()
    conn = db_mod.open_store(path, create=True, ensure=lambda c: calls.append(1))
    conn.close()
    assert calls == [1, 1], "a new file is a new store and gets its schema"


def test_a_rebuild_replaces_file_labels_and_keeps_provider_labels(tmp_path):
    from spica.queries import index as index_queries

    conn = navidrome.connect(tmp_path / "index.db")
    insert_track(conn, id="a", uri="http://navidrome/a.flac", title="A",
                 artist="Band", album_artist="Band")
    with conn:
        conn.executemany(
            "INSERT INTO track_genres (track_id, label, source) VALUES (?,?,?)",
            [("a", "Old Tag", "tag"), ("a", "Rock", "musicbrainz"),
             ("a", "Latin Rock", "release-group"), ("a", "Inferred", "inferred"),
             ("a", "By hand", "manual")],
        )

    with conn:
        index_queries.replace_file_labels(conn, [("a", "New Tag", "tag")])

    rows = {(row["label"], row["source"]) for row in conn.execute(
        "SELECT label, source FROM track_genres WHERE track_id = 'a'")}
    assert ("New Tag", "tag") in rows and ("Old Tag", "tag") not in rows
    assert {("Rock", "musicbrainz"), ("Latin Rock", "release-group"),
            ("Inferred", "inferred"), ("By hand", "manual")} <= rows


def test_orphan_track_rows_are_deleted(tmp_path):
    conn = navidrome.connect(tmp_path / "index.db")
    with conn:
        insert_track(
            conn, id="keep", uri="http://navidrome/keep.flac", title="Keep",
            artist="Band",
        )
        conn.executemany(
            "INSERT INTO track_genres (track_id, label, source) VALUES (?,?,?)",
            [("keep", "Rock", "musicbrainz"), ("gone", "Rock", "musicbrainz"),
             ("gone", "Old", "tag")],
        )
        conn.execute(
            "INSERT INTO track_raw_genres (track_id, raw) VALUES (?,?)",
            ("gone", "Raw"),
        )
        conn.executemany(
            "INSERT INTO track_popularity (track_id, playcount, users, source, fetched_at)"
            " VALUES (?,?,?,?,?)",
            [("keep", 10, 1, "listenbrainz", 1), ("gone", 5, 1, "listenbrainz", 1)],
        )
        conn.execute(
            "INSERT INTO track_genre_veto (track_id, label) VALUES (?,?)",
            ("gone", "Rock"),
        )

    with conn:
        counts = index_queries.delete_orphan_track_rows(conn)

    assert counts == {
        "track_genres": 2,
        "track_raw_genres": 1,
        "track_popularity": 1,
        "track_genre_veto": 1,
    }
    assert {row["track_id"] for row in conn.execute(
        "SELECT track_id FROM track_genres")} == {"keep"}
    assert {row["track_id"] for row in conn.execute(
        "SELECT track_id FROM track_popularity")} == {"keep"}
    assert conn.execute("SELECT COUNT(*) FROM track_raw_genres").fetchone()[0] == 0
    assert conn.execute("SELECT COUNT(*) FROM track_genre_veto").fetchone()[0] == 0


def test_a_rebuild_prunes_orphans_only_after_a_clean_pass(tmp_path, monkeypatch):
    conn = navidrome.connect(tmp_path / "index.db")
    with conn:
        insert_track(
            conn, id="old", uri="http://navidrome/old.flac", title="Old",
            artist="Band",
        )
        conn.execute(
            "INSERT INTO track_genres (track_id, label, source) VALUES (?,?,?)",
            ("old", "Rock", "musicbrainz"),
        )
        conn.execute(
            "INSERT INTO track_popularity (track_id, playcount, users, source, fetched_at)"
            " VALUES (?,?,?,?,?)",
            ("old", 10, 1, "listenbrainz", 1),
        )

    monkeypatch.setattr(navidrome.subsonic, "scan_status", lambda: {
        "scanning": False, "lastScan": "mark-1"})
    monkeypatch.setattr(
        navidrome.subsonic, "iter_albums",
        lambda: [{"id": "bad", "name": "Bad album"}],
    )
    def broken(_album_id):
        raise RuntimeError("album did not page")
    monkeypatch.setattr(navidrome.subsonic, "album_songs", broken)

    partial = navidrome.rebuild_index(conn, log=lambda *a: None, page_error=False)

    assert partial.failed == 1
    assert conn.execute("SELECT COUNT(*) FROM track_genres").fetchone()[0] == 1
    assert conn.execute("SELECT COUNT(*) FROM track_popularity").fetchone()[0] == 1

    monkeypatch.setattr(navidrome.subsonic, "iter_albums", lambda: [])
    clean = navidrome.rebuild_index(conn, log=lambda *a: None, page_error=False)

    assert clean.failed == 0
    assert conn.execute("SELECT COUNT(*) FROM track_genres").fetchone()[0] == 0
    assert conn.execute("SELECT COUNT(*) FROM track_popularity").fetchone()[0] == 0


def test_index_meta_roundtrip(tmp_path):
    conn = navidrome.connect(tmp_path / "index.db")
    index_queries.set_meta(conn, "digest", "abc")
    conn.commit()

    assert index_queries.meta(conn, "digest") == "abc"
    assert index_queries.meta(conn, "missing", "fallback") == "fallback"


def test_the_library_digest_ignores_the_rebuild_clock():
    row = ("id", "uri", "title", "artist", "album", "album_id", 1, 1999, "Rock",
           200, 111, "mbz-album", "mbz-track", "artist-id", "album artist",
           "album-artist-id", "album artist", -6.0, 0.9, "flac")
    later = row[:10] + (222,) + row[11:]
    labels = [("id", "Rock", "tag")]

    assert navidrome._library_digest([row], labels) == \
        navidrome._library_digest([later], labels)

    changed = row[:2] + ("another title",) + row[3:]
    assert navidrome._library_digest([row], labels) != \
        navidrome._library_digest([changed], labels)
