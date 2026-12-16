# Working on Spica

`main` is the release line and it is protected: nothing lands on it except a squashed
pull request. There is no `dev` branch — every change starts from `main` and goes back
to it.

## The loop

```sh
git switch main && git pull
git switch -c <topic>          # e.g. fix-ledger-times, feat-requests
# work, commit as often as you like
git push -u origin <topic>
gh pr create --fill            # or open it in the browser
gh pr merge --squash --delete-branch
```

The merge is always a squash, titled with the PR title and bodied with the PR
description, and the branch is deleted automatically. So `main` reads as one entry per
change, and the branch is where the messy part lives.

## Commit messages

Write the subject as the sentence the squashed commit should read on `main` — it is
what people see in the log. Imperative, no prefix conventions, no emoji:

```
Fix the ledger's clock across an off-air gap
Add artist shortlists to stations
```

The body says *why*, and quotes numbers when there are numbers to quote ("prog 2,210,
prog + guest 2,248"). Documentation is part of the change: if behaviour moves, the
README moves in the same PR.

## Tests

```sh
gofmt -l cmd internal    # must print nothing
go vet ./...
go test -race ./...
```

The project targets Go 1.26+ (the module is built with Go 1.27 in CI). Tests are
hermetic: no model, no network, no Navidrome and no station.

Hermetic on purpose: no model, no network, no Navidrome and no station. Tests use
temporary state/config directories, so no test can touch a real `state/` — the
directory that is on air. What is covered is the part that has to be right: the
candidate set and its guards, the fallback, top-k and argmax, the feature store and
its versions, the analyzer's flatten/dedupe/embed path, and numeric parity for the
ranker/tagger forward pass.

A test that cannot fail is not worth its runtime: break the behaviour deliberately and
watch the test go red before trusting it.

## Code, comments and docs

Source reads like ordinary engineering prose; the radio voice belongs in the README and
templates.

1. The first docstring line says what a function returns or does, in the imperative,
   using the parameter names. No persona, no metaphor.
2. At most one short paragraph follows, and only for a non-obvious constraint:
   ordering, a transaction boundary, a retry policy, why a fallback exists.
3. No changelog. Delete "used to", "the old", "which is why", "for ever" and the rest
   of the bug archaeology; that belongs in the commit or PR.
4. A module docstring is one to three sentences: what the module is, what it talks to,
   and what it deliberately does not do.
5. Comments explain *why*, not *what*, and never narrate a previous implementation. If
   a comment does not help a stranger predict behaviour, delete it.
6. Product words in code have one plain name each. The mapping lives in
   [`docs/glossary.md`](docs/glossary.md); user-facing copy may keep the radio voice.

## Running it locally

```sh
go build -o spica ./cmd/spica
go build -o spica-worker ./cmd/spica-worker
SPICA_CONFIG=./config SPICA_STATE=./state \
  ICECAST_SOURCE_PASSWORD=dev NAVIDROME_URL=http://localhost:4533 \
  ./spica serve
```

`./spica bootstrap` writes the three config files a fresh install needs if they are
missing, and `./spica-worker` runs background jobs. The CLI also exposes `spica models
status|sync|rollback`, `spica liqgen`, `spica audit` and `spica simulate`; the worker
binary exposes `reflatten` and `compare-extractor`. Package responsibilities mirror the
plan in [`docs/go-port-plan.md`](docs/go-port-plan.md): `cmd/spica` is MIT and must not
import `internal/analyzer`; `cmd/spica-worker` carries the AGPL analyzer path. The containers are described in
`deploy/README.md`; the full picture of how a pick happens is in `README.md`.

## Releasing

Tagging `main` publishes the image:

```sh
git switch main && git pull
git tag -a v<version> -m "<version>"
git push origin v<version>
```

`.github/workflows/release.yml` builds `linux/amd64` and `linux/arm64` and pushes
`ghcr.io/rxavier/spica` with the version, the minor tag, and `latest`.

The release version and image tags live in the git tags and `deploy/compose.yaml`, and
the version is bumped in the pull request that changes behaviour — not in a release
pull request afterwards. A published tag is immutable: anything that misses it is a
patch release, never a moved tag.
