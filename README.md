# Hetchy

A Git server over HTTPS, written in Go, that keeps all of its data in object
storage (GCS or any S3-compatible bucket, including an on-prem one). It is
one stateless program with nothing on local disk: run one instance or many,
on Cloud Run, Kubernetes, or any machine that runs a container.

One bucket holds any number of repositories. Besides Git's smart-HTTP protocol
(`/<repo>.git`), Hetchy offers a JSON API ([api/openapi.yaml](api/openapi.yaml)):

- **Commits:** apply a set of changes as one idempotent commit on a branch,
  optionally only if the branch has not changed since the caller read it.
  Missing repositories and branches are created.
- **Reads:** resolve any commit-ish, list its trees, read its files.

**Status:** before 1.0. The bucket's format is versioned, but until then a
release may replace it with no migration, so do not make it the only copy of
anything. `hetchy export` writes any repository out as an ordinary Git one
([Recovery](docs/DEPLOY.md#recovery)).

## Quick start

Run it with everything in memory and no authentication, to try it (Docker
works the same):

```sh
podman run --rm -p 127.0.0.1:8080:8080 -e HETCHY_STORE=memory -e HETCHY_AUTH=none \
  ghcr.io/amutable/hetchy
```

Then push any repository to it, from another terminal:

```sh
cd some-repository
git push http://localhost:8080/demo.git HEAD:main
git clone http://localhost:8080/demo.git demo-copy
```

To keep the data, give it a bucket: `HETCHY_STORE=gcs` or `s3`, and
`HETCHY_BUCKET`. [docs/DEPLOY.md](docs/DEPLOY.md) has every setting, and how
to deploy to Google Cloud Run with Google sign-in, to other clouds, and
on-prem.

## The container image

`ghcr.io/amutable/hetchy`, for `linux/amd64` and `linux/arm64`. Each release
is tagged with its version (`1.2.3`), its series (`1.2`, `1`) and `latest`;
a pre-release only with its version. To deploy, name a version, or better a
digest. Every push to the `main` branch that passes CI is published too, as
`main` (the newest) and `main-` with the start of its commit
(`main-4701a5f`), to try what is not released yet.

The image holds the server, CA certificates, time zones, and the licenses of
everything in it (`/licenses`), on
[distroless](https://github.com/GoogleContainerTools/distroless): no shell
and no package manager. It runs as user 65532, needs no privileges, and
writes nothing to its file system, so it can run read-only
(`--read-only --cap-drop=ALL`). A software bill of materials and the record
of its build are attached to it in the registry.

`scripts/check-image` checks all this of an image, as CI does before and
after publishing one; `task image` builds one and checks it.

## Using it

The examples use the server from the quick start. One with authentication
needs Git set up once with a credential helper
([docs/DEPLOY.md](docs/DEPLOY.md#4-set-up-git-each-developer-once)).

```sh
HOST=http://localhost:8080
```

**With Git**, like any Git server. Pushing to a repository that does not
exist creates it. A repository's name is up to eight parts separated by
`/` (`demo`, `yourname/demo`), 200 characters in all; each part starts
with a letter or digit and holds only letters, digits, `.`, `_` and `-`,
and does not end in `.git` or `.lock`. Nothing more about names is
enforced: grouping by person or team is up to you.

```sh
cd some-repository
git push $HOST/yourname/demo.git main           # creates yourname/demo
git clone $HOST/yourname/demo.git demo-copy
git clone --depth=1 $HOST/yourname/demo.git     # shallow and partial clones work
git clone --filter=blob:none $HOST/yourname/demo.git
```

A repository created by a push takes the pushed repository's object
format, SHA-1 or **SHA-256** (Git's newer format: start one with
`git init --object-format=sha256`); one created through the API is SHA-256
unless the commit names `sha1` or the server is configured otherwise
(`HETCHY_DEFAULT_OBJECT_FORMAT`). A repository's format never changes: Git
refuses to push a repository of the other format to it ("the receiving end
does not support this repository's hash algorithm"). Clones take the
repository's format by themselves.

A force push that would remove commits is refused once, with the commits it
would remove; repeat the same push within a minute to confirm it.

**With the API** ([api/openapi.yaml](api/openapi.yaml)). The repository name
is URL-encoded (`/` is `%2F`). A commit is sent as JSON, with each file's
content inside it, or as a multipart form, with each file sent as it is (any
bytes, no encoding). On a server with authentication, add
`-H "Authorization: Bearer $TOKEN"` to each request, with the same token Git
sends as its password.

```sh
REPO=yourname%2Fdemo
# Commit a file to main (the repository and branch are created if missing).
curl -s -X POST "$HOST/api/v1/repos/$REPO/commits" \
  -H 'Content-Type: application/json' \
  -d '{"branch": "main", "message": "Add hello",
       "author": {"name": "Your Name", "email": "you@example.com"},
       "changes": [{"op": "put", "path": "hello.txt", "content": "hello\n"}]}'
# Commit files as they are: a part named commit (the same JSON, with no
# content in its puts), first, then a part for each put, named by its path.
curl -s -X POST "$HOST/api/v1/repos/$REPO/commits" \
  -F 'commit={"branch": "main", "message": "Add a picture",
              "author": {"name": "Your Name", "email": "you@example.com"},
              "changes": [{"op": "put", "path": "images/logo.png"}]};type=application/json' \
  -F 'images/logo.png=@logo.png'
# Read them back.
curl -s "$HOST/api/v1/repos/$REPO/tree?rev=main"
curl -s "$HOST/api/v1/repos/$REPO/blob?rev=main&path=hello.txt"
```

Limits:

- **Each object** a push holds (one version of one file, uncompressed) may
  be up to a tenth of the memory limit of the container instance serving
  it: 102 MiB when each instance is given 1 GiB of memory (above GitHub's
  100 MiB a file), 51 MiB when given 512 MiB. A push over it is
  refused before anything is stored, naming the object's size and the limit.
- **A push or clone as a whole** has no size limit, but must finish within
  the request time limit of whatever serves it: at most an hour on Cloud Run.
- **A commit through the API**, as JSON, may be at most 32 MiB: nearly that
  much text, or about 24 MiB of binary files (base64-encoded, a third
  larger). As a multipart form, each file may be as large as an object in a
  push, and the request as a whole up to 2 GiB. (Cloud Run itself refuses
  HTTP/1.1 requests over 32 MiB; `curl` uses HTTP/2 for HTTPS, which it
  does not limit.)

When the server is busy it tells Git to retry, rather than failing partway.

## Performance

**Against Git's own server, on one machine.** The same synthetic repository
(1,050,000 objects, a 173 MB pack), pushed, cloned, then 200 more commits
pushed and fetched, from Git 2.47 on a machine of four CPUs, against
Hetchy (storage: the GCS emulator; memory budget 410 MiB, as
`scripts/deploy-gcp` gives a 512 MiB instance) and against
`git http-backend` (Git's standard HTTP server, on local disk). Memory is
each server's peak, with the Git processes `http-backend` starts. Measured
2026-11-25 with `scripts/scale-test` (and `SERVER=http-backend`); a second
run of each agreed within a second.

| | Hetchy | git http-backend |
|---|---|---|
| push | **20.8 s**, 431 MiB | 25.5 s, **310 MiB** |
| clone | **22.7 s**, **259 MiB** | 23.7 s, 504 MiB |
| push 200 more commits | 0.4 s, 76 MiB | **0.3 s**, **41 MiB** |
| fetch them | 0.5 s, 170 MiB | **0.3 s**, **8–72 MiB** |

What this does and does not show:

- Large pushes and clones run about as fast as Git's own server, though
  Hetchy resolves a push's deltas on one core where Git uses every core it
  has; a clone sends stored packs as they are rather than building a new
  one.
- Hetchy's memory is its budget, not its need: it fills caches up to the
  share of the instance it is given, and stays there whatever the size of
  the repository. Git's server needs little for small work, and more as
  repositories grow (its clone here already used more than Hetchy's).
- The emulator answers in about a millisecond. Real object storage takes
  tens of milliseconds a call, which this comparison hides; see below.
- A production Git server (GitHub's, or one with reachability bitmaps)
  starts sending a clone sooner than plain `http-backend` does.

**At ten million objects, with object storage's latency.** Locally, with
`scripts/scale-test` on a repository of 10,080,000 objects (a 1.7 GB pack),
and every store call delayed as GCS delays it (`HETCHY_STORE_LATENCY=30ms`:
30 ms a read, 60 ms a write, 100 MB/s; memory budget 410 MiB). Each step
is against a server just started, so nothing is cached. The time is the
Git client's; the server's is its own time on the step's requests, from
its access log. 2026-11-25:

| | Time | Server's time | Store reads | Server peak memory |
|---|---|---|---|---|
| push (10,080,000 objects) | 294.1 s | 222.5 s | 483 | 419 MiB |
| clone | 237.9 s | 78.7 s | 380 | 269 MiB |
| push 200 more commits | 1.1 s | 1.0 s | 13 | 74 MiB |
| fetch them | 1.7 s | 1.5 s | 525 | 222 MiB |

Most of a clone's time is Git indexing what it receives. Most of a cold
fetch's reads are lookups in the large pack's index (280 MB at ten million
objects), each about one round trip. The delays
were checked against Cloud Run's access log: the same steps made the same
number of reads, of the same size, as they do against GCS.

**Against a traditional Git server on GCP.** `scripts/compare-gcp` runs
`scripts/scale-test` from a laptop, over the internet, against Hetchy on
a Cloud Run deployment (one CPU) and
against `git http-backend` under Apache on a Compute Engine e2-standard-2
(2 vCPUs, 8 GB, a persistent disk), both in us-central1, on the same
ten-million-object repository; the VM repacks with reachability bitmaps
before its clone, as a real server's maintenance would. Memory is the
server's peak: Cloud Run's metrics for Hetchy, the Git processes' summed
resident memory on the VM, whose column was measured 2026-11-24. Hetchy's
column was measured 2026-11-25 on an instance of 512 MiB; Cloud Run's
metrics give its memory by the minute, so a phase's figure is the peak
of the minutes it spans:

| | Hetchy, Cloud Run + GCS | git-http-backend, e2-standard-2 |
|---|---|---|
| push (10,080,000 objects, 1.7 GB) | 937.0 s, **≈450 MiB** | **483.8 s**, 1,988 MiB |
| maintenance: repack with bitmaps | **none needed** | 478.5 s |
| clone (`git fsck --strict` clean) | 247.6 s, **≈450 MiB** | **104.4 s**, 3,872 MiB |
| push 200 more commits | 2.4 s, ≈410 MiB | **0.9 s**, **200 MiB** |
| fetch them | 5.0 s, **≈410 MiB** | **1.1 s**, 426 MiB |

The two runs went over the laptop's connection a day apart: Hetchy's
push was sent at 2.4 MiB/s and its clone received at 7.5 MiB/s, so most
of those two steps is the connection, which this comparison does not
hold equal. The VM's server is the more typical deployment; what the
comparison weighs is a persistent machine sized for its largest repository (8 GB
here, of which a clone used nearly 4) against an instance of 512 MiB that
exists only while serving and keeps nothing on disk.

To measure for yourself: `scripts/scale-test` (locally, or against a
deployment with `REMOTE=…`), `scripts/compare-gcp` for the comparison
above, and `scripts/load-test` for behaviour under load.

## The name

Hetchy is named after [Hetch Hetchy](https://www.nps.gov/yose/planyourvisit/hetchhetchy.htm),
the valley in Yosemite National Park that holds a reservoir. Hetchy is a reservoir too, for
repositories.

## Development

Open the checkout in its devcontainer (`.devcontainer/`). It provides Go, Task,
an S3-compatible store (SeaweedFS, at `$S3_ENDPOINT`) and a GCS emulator
(fake-gcs-server, at `$STORAGE_EMULATOR_HOST`), which the tests run against.

```sh
task build   # go build ./...
task test    # go test ./..., with the race detector
task image   # build the container image and check it (on the host, with podman)
task lint    # go vet and gofmt
task serve   # run the server on an in-memory store at :8080
task tla     # model-check the TLA+ spec of the update protocol (specs/)
task tla:hazards  # confirm the model still catches the hazards it rules out
```

How data is laid out and why the update protocol is safe:
[docs/ARCHITECTURE.md](docs/ARCHITECTURE.md). What comes next:
[docs/BACKLOG.md](docs/BACKLOG.md). Reporting a vulnerability:
[SECURITY.md](SECURITY.md).

**Releasing.** A version tag on `main` publishes the image under that version
to GitHub's container registry and the binaries as a GitHub release, once CI passes
(`.github/workflows/ci.yml`); a tag with a suffix (`v1.2.3-rc.1`) is a
pre-release, and does not move `latest`:

```sh
git tag v0.1.0 && git push origin v0.1.0
```

## License

Copyright 2026 Amutable, under the [Apache License 2.0](LICENSE). Binaries
and images include third-party software under its own licenses, listed in
the `THIRD-PARTY-NOTICES` shipped with each.
