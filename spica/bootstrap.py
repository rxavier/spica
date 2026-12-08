"""First run: write the config a fresh install needs, and nothing else.

A new install has three files that must exist before anything can play —
`icecast.xml`, `stations.json` and `spica.liq`. Making the operator write them by
hand is the difference between "docker compose up" and an afternoon. So on start
the picker (and the worker, in case it comes first) calls `ensure()`, which creates
whatever is missing and never touches a file that already exists.

Passwords come from the environment when given, and are generated when not — the
generated ones are printed once, because the Icecast source password has to match
what the mixer uses, and both read it from `ICECAST_SOURCE_PASSWORD`.
"""

from __future__ import annotations

import json
import os
import secrets
from urllib.parse import urlsplit

from . import config, liqgen
from .atomic import atomic_write

ICECAST_XML = """<?xml version="1.0" encoding="UTF-8"?>
<icecast>
    <location>{location}</location>
    <admin>{admin}</admin>
    <hostname>{hostname}</hostname>

    <limits>
        <clients>25</clients>
        <sources>40</sources>
        <queue-size>524288</queue-size>
        <client-timeout>30</client-timeout>
        <header-timeout>15</header-timeout>
        <source-timeout>10</source-timeout>
        <burst-size>65536</burst-size>
    </limits>

    <authentication>
        <source-password>{source_password}</source-password>
        <relay-password>{source_password}</relay-password>
        <admin-user>admin</admin-user>
        <admin-password>{admin_password}</admin-password>
    </authentication>

    <listen-socket>
        <port>8000</port>
    </listen-socket>

    <paths>
        <logdir>/tmp</logdir>
        <webroot>/usr/share/icecast/web</webroot>
        <adminroot>/usr/share/icecast/admin</adminroot>
    </paths>

    <logging>
        <accesslog>access.log</accesslog>
        <errorlog>error.log</errorlog>
        <loglevel>3</loglevel>
    </logging>

    <!-- Metadata is UTF-8 end to end. Without this Icecast converts a source's
         UTF-8 metadata to Latin-1 (its default for non-Ogg mounts), and every
         character outside Latin-1 becomes "*" in the title a player displays. -->
    <mount type="default">
        <charset>UTF-8</charset>
    </mount>

    <!-- Browser players that demux ICY themselves (icecast-metadata-player and
         friends) need to send Icy-MetaData and read the icy-* response headers.
         The streams are public by design; this does not open the admin pages. -->
    <http-headers>
        <header name="Access-Control-Allow-Origin" value="*" />
        <header name="Access-Control-Allow-Headers" value="Icy-MetaData, Range" />
        <header name="Access-Control-Expose-Headers" value="icy-metaint, icy-br, icy-description, icy-genre, icy-name, icy-url, icy-pub, ice-audio-info, content-type, content-length" />
    </http-headers>
</icecast>
"""

def missing_mount_defaults(path) -> list[str]:
    """The global blocks a current icecast.xml needs, without touching the file.

    Fresh installs write both. An operator-edited file is left alone; this only says
    what is missing so the startup log can point at the upgrade notes.
    """
    try:
        text = path.read_text(encoding="utf-8")
    except OSError:
        return []
    missing: list[str] = []
    if "<charset>" not in text:
        missing.append("UTF-8 metadata charset")
    if "<http-headers>" not in text:
        missing.append("CORS headers")
    return missing


STARTER_STATIONS = {
    "stations": [
        {
            "id": "main",
            "name": "Everything",
            # No includes anywhere is the whole-library sentinel: the default
            # station can air as soon as the container comes up.
            "include_artists": [],
            "exclude_artists": [],
            "include_albums": [],
            "exclude_albums": [],
            "include_tracks": [],
            "exclude_tracks": [],
            "pick_mode": "topk",
            "pick_k": config.DEFAULT_PICK_K,
            "pick_temperature": config.DEFAULT_PICK_TEMPERATURE,
            "always_pick": True,
            "penalize_year": True,
            "penalize_artist": True,
        }
    ]
}


def _env(name: str, default: str = "") -> str:
    return (os.environ.get(name) or default).strip()


def ensure(verbose: bool = True) -> list[str]:
    """Create the missing pieces of a first install. Returns what it wrote."""
    config.ensure_dirs()
    config.CONFIG_DIR.mkdir(parents=True, exist_ok=True)
    config.STATE_DIR.mkdir(parents=True, exist_ok=True)
    made: list[str] = []

    icecast = config.CONFIG_DIR / "icecast.xml"
    if not icecast.exists():
        source_password = _env("ICECAST_SOURCE_PASSWORD") or secrets.token_hex(16)
        admin_password = _env("ICECAST_ADMIN_PASSWORD") or secrets.token_hex(16)
        fd = os.open(icecast, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            f.write(
                ICECAST_XML.format(
                    location="Spica",
                    admin="admin@example.com",
                    # The address listeners use: the same one in stream links.
                    hostname=urlsplit(config.PUBLIC_URL).hostname or "localhost",
                    source_password=source_password,
                    admin_password=admin_password,
                )
            )
        made.append("icecast.xml")
        if verbose and not _env("ICECAST_SOURCE_PASSWORD"):
            print(
                "spica: generated an Icecast source password — set "
                f"ICECAST_SOURCE_PASSWORD={source_password} in your .env and restart,\n"
                "       or keep it here and give the mixer the same value.",
                flush=True,
            )

    if verbose:
        missing = missing_mount_defaults(icecast)
        if missing:
            print(
                f"spica: config/{icecast.name} is missing {', '.join(missing)}. "
                "An existing install needs the one-time edit in deploy/README.md; "
                "until Icecast is restarted with it, non-Latin-1 titles are mangled "
                "and browser ICY players may fail.",
                flush=True,
            )

    stations = config.CONFIG_DIR / "stations.json"
    if not stations.exists():
        atomic_write(stations, json.dumps(STARTER_STATIONS, indent=2) + "\n")
        made.append("stations.json")

    script = config.CONFIG_DIR / "spica.liq"
    if not script.exists():
        password = _env("ICECAST_SOURCE_PASSWORD")
        if not password:
            # read what the generated icecast.xml carries, so the two agree
            try:
                text = icecast.read_text(encoding="utf-8")
                password = text.split("<source-password>")[1].split("</source-password>")[0]
            except (OSError, IndexError):
                password = ""
        atomic_write(script, liqgen.render(config.load_stations(stations), password))
        made.append("spica.liq")

    if made and verbose:
        print(f"spica: first-run setup wrote {', '.join(made)} in {config.CONFIG_DIR}", flush=True)
    return made


if __name__ == "__main__":
    ensure(verbose=True)
