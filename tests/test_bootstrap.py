"""First run writes the config a fresh install needs, without exposing secrets."""

from __future__ import annotations

import stat

from spica import bootstrap, config


def test_icecast_file_is_private(tmp_path, monkeypatch):
    monkeypatch.setattr(config, "CONFIG_DIR", tmp_path)
    monkeypatch.setattr(config, "STATE_DIR", tmp_path)
    bootstrap.ensure(verbose=False)
    mode = stat.S_IMODE((tmp_path / "icecast.xml").stat().st_mode)
    assert mode & 0o077 == 0, "icecast.xml holds passwords and must not be group/world readable"


def test_a_new_icecast_file_has_a_utf8_charset_and_cors(tmp_path, monkeypatch):
    monkeypatch.setattr(config, "CONFIG_DIR", tmp_path)
    monkeypatch.setattr(config, "STATE_DIR", tmp_path)
    bootstrap.ensure(verbose=False)
    text = (tmp_path / "icecast.xml").read_text(encoding="utf-8")
    assert "<charset>UTF-8</charset>" in text
    assert "Access-Control-Allow-Origin" in text
    assert "Icy-MetaData" in text


def test_startup_warns_when_icecast_lacks_the_mount_defaults(
    tmp_path, monkeypatch, capsys
):
    monkeypatch.setattr(config, "CONFIG_DIR", tmp_path)
    monkeypatch.setattr(config, "STATE_DIR", tmp_path)
    (tmp_path / "icecast.xml").write_text(
        "<icecast><authentication><source-password>x</source-password></authentication></icecast>",
        encoding="utf-8",
    )

    bootstrap.ensure(verbose=True)

    out = capsys.readouterr().out
    assert "UTF-8 metadata charset" in out
    assert "CORS headers" in out
    assert "deploy/README.md" in out


def test_a_fresh_install_does_not_warn(tmp_path, monkeypatch, capsys):
    monkeypatch.setattr(config, "CONFIG_DIR", tmp_path)
    monkeypatch.setattr(config, "STATE_DIR", tmp_path)

    bootstrap.ensure(verbose=True)

    out = capsys.readouterr().out
    assert "deploy/README.md" not in out
    assert bootstrap.missing_mount_defaults(tmp_path / "icecast.xml") == []
