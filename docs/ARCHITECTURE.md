# Architecture

Hetchy is a Git server whose only state is an object store bucket. Any number
of stateless server instances (Cloud Run Functions, containers, a binary
on-prem) can serve the same bucket at once. Correctness rests on one primitive
every supported store provides: a conditional write.

## The store

`internal/store` defines the interface; `gcsstore` and `s3store` implement it,
and `storetest` is the conformance suite both must pass.

| Operation | GCS | S3 |
|---|---|---|
| Version of an object | generation number | ETag |
| Create only if absent | `ifGenerationMatch=0` | `If-None-Match: *` |
| Replace only if unchanged | `ifGenerationMatch=<gen>` | `If-Match: <etag>` |
| Refused | 412 | 412, or 409 under a concurrent conditional write, or 404 for `If-Match` on a missing key |

All of these map to `store.ErrPrecondition`. The conformance suite proves on
each backend that a stale version is refused and that of eight concurrent
writers with the same condition exactly one wins. It passes against
fake-gcs-server and SeaweedFS in the devcontainer; set `GCS_TEST_BUCKET` or
`S3_TEST_BUCKET` to run it against the real services.

An on-prem S3 store must enforce `If-Match` and `If-None-Match` on `PutObject`.
SeaweedFS does; run the suite against any other before relying on it.

## Repository layout

Everything Hetchy keeps is in the bucket, under one prefix per repository;
there is nothing else to back up. This is storage format 1. Before Hetchy
1.0 a release may replace it with another, and need not migrate data or read
the old one; what it may not do is change it unnoticed (Format versions).

```
repos/<repo>/manifest.json                        mutable: compare-and-swap only
repos/<repo>/packs/pack-<checksum>-<upload>.chunks  immutable: the descriptor
repos/<repo>/packs/pack-<checksum>-<upload>.idx     immutable: Git's index, v2
repos/<repo>/packs/pack-<checksum>-<upload>.entries immutable: the entry list
repos/<repo>/packs/pack-<checksum>-<upload>.graph   immutable: the commit graph
repos/<repo>/chunks/<upload>/000000, 000001, …     immutable: the pack's bytes
repos/<repo>/chunks/<other id>/000000, …           temporary: spilled work
```

`<repo>` is the repository's name, slashes and all (`team/project`).
`<checksum>` is the pack's trailing checksum in hex, as Git names packs, and
`<upload>` a random 16-hex-digit id given to each upload, so the same pack
uploaded twice is two packs (see below).

**Object formats.** Each repository has one object format, SHA-256 or
SHA-1, recorded in its manifest when it is created and never changed. Ids,
checksums and everything stored that holds them are that format's length:
32 bytes (64 hex digits) for SHA-256, 20 (40) for SHA-1.

A push creates a repository in the pushed repository's format. Git checks,
before it sends anything, that the server's receive-pack advertisement
lists its format among the `object-format` values, and reads that
advertisement in the first; then it names its own in its request. So for
a repository that does not exist yet, receive-pack advertises both, the
deployment's default first, and the push creates the repository in the
format the request names (SHA-1 if it names none, as Git reads such a
request). An existing repository advertises its own alone, and Git
refuses to push one of the other format to it. A repository created
through the API takes the format the commit names, or else the
deployment's default, `HETCHY_DEFAULT_OBJECT_FORMAT` (SHA-256 unless set
to `sha1`). A manifest or pack that records no format is refused. Objects
are hashed as Git hashes them, SHA-1 with collision detection
(`internal/oid`). Translating between formats is not supported; Git does
not offer it either.

**A pack** is Git's: many objects, compressed and mostly deltas, exactly as
the client sent it (or as a commit or consolidation wrote it). It is
written once and never changed, as four kinds of object:

- **Chunks**, `chunks/<upload>/NNNNNN`: the pack's bytes in order, cut into
  pieces of one size (the last shorter), each uploaded as soon as it fills
  while the push is still arriving. The size is a sixteenth of the memory
  budget (28 MiB at 460 MiB; 64 MiB, `repo.DefaultChunkSize`, without
  one), so a pack of any size is never held whole.
- **The index**, `.idx`: Git's pack index, version 2, unchanged (Git
  writes SHA-256 indexes in version 2 too): a fanout table, the object ids
  sorted, their CRCs, their offsets. Read in place to find an object by id.
- **The entry list**, `.entries`: the same entries in pack order, which
  Git would derive from a reverse index and the index together. A header
  (`HENT`; the file's version, 1, and the object format, 1 for SHA-1 and 2
  for SHA-256 as Git numbers them, 16 bits each; the entry count, 64 bits;
  the pack's checksum), then one record per entry: its offset (64 bits), CRC (32 bits) and id, all big-endian. With
  SHA-1 the header is 36 bytes and a record 32; with SHA-256, 48 and 44. A
  full clone reads it straight through to copy the pack as stored.
- **The commit graph**, `.graph`: what walking history needs of each of
  the pack's commits, as Git's commit-graph holds it. The same header, with
  `HGRF` and the commit count, a fanout table of 256 32-bit counts, then one record
  per commit, sorted by id: its id, root tree, committer time (64 bits),
  parent count (32 bits) and two parent slots, all big-endian (92 bytes
  with SHA-1, 140 with SHA-256: 22 MB for the 240,000 commits of the
  ten-million-object test repository). Parents are ids, not positions, as
  a pushed pack's commits mostly have parents in older packs. A commit
  with more than two parents, or headers past the first 64 KiB, is left
  out, and read from the pack. Written by the indexer from the commits it
  hashes (whole) or resolves (deltas), through the same spill to the store
  as the index, so it costs no pass of its own.
- **The descriptor**, `.chunks`, written last: JSON naming the rest.

  ```json
  {"format": 1, "objectFormat": "sha1",
   "checksum": "<pack checksum>", "upload": "<upload>", "size": 59954823,
   "chunks": [{"size": 29360128, "sha256": "…"}, {"size": 29360128, "sha256": "…"},
              {"size": 1234567, "sha256": "…"}],
   "index": {"size": 10081072, "sha256": "…"},
   "entries": {"size": 11520036, "sha256": "…"},
   "graph": {"size": 2761948, "sha256": "…"}}
  ```

  `checksum` and `upload` are those of the pack's name, `size` its length,
  and each stored object is given by its length and the SHA-256 of its
  bytes. Reading a pack relies on the lengths; the hashes are for finding
  which object is damaged (Recovery). A descriptor missing any of it is
  refused. The lengths here are those of a SHA-1 pack of 360,000
  objects (an index is 1,072 + 28 bytes an object, an entry list 36 + 32;
  with SHA-256, 1,088 + 40 and 48 + 44). A descriptor in the store means the
  whole pack is. A pack whose format is not its repository's is refused.

A pack is part of the repository only once the manifest lists it. Until
then it is invisible to every reader; if the write that would have listed
it never happens (a failed push, a lost race), it is garbage, and the
collector removes it once it is older than the grace period. Uploads never
reuse an object already in the store, because an identical earlier upload
that was never listed may be old enough to be collected at any moment (see
Garbage).

**Temporary work** also goes under `chunks/`, with ids no descriptor ever
names: a large push's indexing spills its sorted runs there beyond its
memory share, and a multipart API commit stages files there. Each request
deletes its own when it ends; any left behind by a crash is collected like
an unlisted pack's chunks.

**The manifest**, `manifest.json`, is all of the repository's mutable
state, one JSON object:

| Field | What it holds |
|---|---|
| `format` | The storage format of the manifest, 1. Every write records it, and a manifest without one is refused (see Format versions). |
| `objectFormat` | `sha256` or `sha1`, set when the repository is created (see Object formats). The first write claims it inside the compare-and-swap, so of two writers creating a repository in different formats, the second is refused. |
| `head` | The ref HEAD points to, e.g. `refs/heads/main`. |
| `refs` | Every ref's full name and the object id it points to (hex). |
| `packs` | The packs that make up the repository, newest first, by name (`pack-<checksum>-<upload>`). Objects are looked up in this order. |
| `idempotency` | For each idempotency key of an API commit in the last 24 hours (`RecordTTL`): the ref, the commit made, and when. A retry is answered from it. |
| `writers` | The random id of every write in the last hour (`WriterTTL`), with its time: a writer whose response was lost reads the manifest back and recognises its own write. |
| `confirmations` | Force pushes refused pending confirmation, keyed by pusher, ref, old and new id, with when: the same push within a minute (`ConfirmWindow`) is applied. |
| `retired` | Packs consolidation took off `packs`, with when: kept for readers that opened before, and collected once older than the grace period (`GCGrace`, 2 hours). |

Every change to the repository is one conditional write of this object
(`internal/manifest`; see Updating the manifest). Putting all of the
mutable state in one object means one conditional write changes the
repository atomically: a push's pack and the refs pointing into it appear
together, a multi-ref push is all-or-nothing, and an API commit's ref update
and its idempotency record cannot be split by a crash. Push concurrency is
low, so contention on one object per repository costs nothing that matters,
and no lock service is needed.

**Format versions.** Servers of different versions can share a bucket for a
while: during a rollout, or after a rollback. An older one must not misread
what a newer one wrote, nor erase it when it next writes the manifest. So:

- The manifest records its storage format, `format`, a whole number from 1
  (`manifest.CurrentFormat` is what this server writes and the highest it
  reads). Each pack's descriptor has a `format` of its own, 1, which covers
  the files it names; the entry list and commit graph also carry a version
  each, so that they can be read without it. A repository
  with no manifest starts empty, and its first write records the format.
- A manifest in a newer format than the server knows is refused by
  everything: reads, pushes, commits, collection and consolidation. So is a
  pack whose descriptor is in one. The refused server leaves the manifest
  and every listed pack as they are, logs which format it found, and tells
  the user that the server must be updated (Git's in a `remote` line, the
  API's in a 503, `unavailable`).
- A top-level field of the manifest that a server does not know, in a format
  it does, is kept byte for byte when it writes the manifest. An unknown
  field nested inside a known one is not kept.

A release may therefore add a top-level field without raising the format
only if an older server that keeps the field but ignores it does no harm.
Anything else raises it: a field whose meaning changes, a change inside a
field, or a field that an older server's writes would make wrong.

A release that raises the format must first ship able to read it while
still writing the one before, and only the next release writes it, so that a
rollback of one release never meets data it cannot read.

`internal/repo/testdata/format-1` is a bucket in this format, kept byte for
byte. `TestFormat1` reads it, writes to it, and checks that the server still
makes exactly its files of its packs' bytes, so a change to the format cannot
go in without being seen for one.

## Updating the manifest

`manifest.Update(fn)` is the only way state changes:

1. Read the manifest and its version (absent reads as empty).
2. Apply `fn` to a copy. `fn` decides from what it is given and may refuse.
3. Write the result conditioned on the version read (or on absence).
4. If refused, someone else wrote first: go to 1 with fresh state.

Because `fn` runs against exactly the state the write replaces, a check inside
it is atomic with the write. That is what makes the conditional operations
below safe without locks.

**Ambiguous failures.** A conditional write can land and still be reported as
failed: the response is lost, or the client library retries a request that had
already succeeded and the retry is refused by its own success. Each `Update`
picks a random writer id, and the manifest keeps the ids of all writes in the
last `WriterTTL` (an hour). After any failed write, `Update` reads the manifest
back and treats its own id as success — even if other writers have landed on
top since. Keeping only the last writer's id is not enough: a push whose write
landed, was reported failed, and was then overtaken would answer "rejected"
for a change it made.

**The request deadlines.** A request that uploads a pack must list it within
`MaxUpdate` (ten minutes) of the moment before it wrote the pack's
descriptor: `manifest.UpdateSince` refuses to write after that. This keeps
the writer's id findable (`WriterTTL` is an hour) and is what makes garbage
collection safe (below). The chunks before it have a deadline of their own:
a writer whose first chunk is older than `MaxUpload` (an hour, Cloud Run's
longest request timeout) refuses to write the descriptor, so a slow upload,
on Cloud Run or a standalone server, can never name a chunk the collector
may already have judged abandoned.

**Duplicate requests.** A caller that times out sends the same request again,
and the two may run at once; both pass any check made on arrival. So **every
`fn` must recognise a change already made** and not make it again:

- a ref update checks the ref's old value (Git's own push semantics do this);
- an API commit checks its idempotency key (below).

## Verification

`specs/ManifestUpdate.tla` models this protocol: commit API callers that resend
while their first request still runs, pushes, lost acknowledgements, rebuilds
on a moved branch, request deadlines, and the garbage collector's separate
reads of the bucket and the manifest. TLC checks that everything the manifest
names exists, a change is applied at most once, a conflict or a rejection is
answered only for a change never applied, success only for one that was, and
a conditional write lands only on the head its caller read. Packs are
modelled chunked: a pack is uploaded as chunks, then a descriptor naming
them, which the manifest lists; requests can be cut off at any point; and the
collector also deletes old chunks no descriptor names (the model's
`RequestDeadline` is `MaxUpload`'s check). `task tla` runs three
configurations: `ManifestUpdate.cfg` (two callers resending, one pusher, one
chunk per pack; no collector), `ManifestUpdateGC.cfg` (one caller, one
pusher, two chunks per pack, request timeouts, the collector, and packs and
chunks aging) and `ManifestUpdateGC2.cfg` (the same with two callers and no
pusher). Three writers with the collector, or resends with it, take hours to
check, so no configuration has them; each pair of concerns is covered by one
of the three.

`specs/hazards/` holds the designs this rejects, each a configuration TLC must
find a counterexample for (`task tla:hazards`): keeping only the last writer's
id, skipping the idempotency check inside the update, collecting without a
grace period, writers ignoring the deadline, the collector reading the
manifest before finding old packs, and a request outliving the grace period
(`NoRequestDeadline.cfg`: a slow upload's first chunk is collected as an
abandoned one). If a change to the spec makes one of them pass, the model has
stopped seeing the hazard.

## Reading: snapshots and ranged reads

`repo.Repos.Open` reads a repository's manifest and builds a **snapshot**: an
object database of exactly the packs that manifest lists, read **in place**,
from their chunks in the store. Nothing is downloaded whole and nothing is
written to local disk, so a pack larger than the instance's memory is
readable, and a request reads only the parts of packs it needs. Indexes and
entry lists are read in place too (`internal/repo/inplace.go`): each pack's
descriptor and the headers of its index and entry list (about a kilobyte)
are loaded once per instance (a cold repository's packs concurrently), and
a lookup reads only the blocks its binary search touches, so memory does not
grow with the number of objects a repository holds. Walks of history
(painting a fetch, the client's commits, deepening, ancestry checks,
revisions like `main~3`) take commits from the packs' commit graphs, read
in 4 MiB blocks, so that on a fresh instance a large repository's whole
history is a handful of reads rather than an index lookup and an object
for each commit; a commit no graph has is read from its pack. Everything
is read by ranged reads of blocks; all of it is immutable, so it shares one
in-memory cache across all requests, which evicts least-recently-used
entries above `HETCHY_CACHE_MAX_BYTES`. What is read once
from end to end (a full clone's entry lists, the ids of every object) is
streamed past the cache rather than evicting what other requests use. Hetchy
reads pack entries itself (`readPack.object`): an offset delta's base is
read by its offset and a reference delta's through the index, so no table
from offsets to ids is built. Decoded objects (delta bases among them) have
a cache of their own, shared by every request too. Because a snapshot
sees only listed packs, a read can never pick up objects from a pack whose
push lost its race. A pack's index and entry list must name the pack its
descriptor names, and hold as many entries as each other; a chunk shorter
than its descriptor says fails the reads that reach it. Reads do not
re-verify the pack's checksum (Git does not on every read either): it was
checked when the pack was indexed.

Every request works on one snapshot: refs are resolved once against its
manifest and every object read after that is immutable, so a concurrent push
can never mix two states in one answer.

**Few round trips.** On Cloud Run a read from GCS waits about 110 ms however
small it is, so what makes a request slow is how many reads wait on one
another:

- Scattered reads (index lookups, single objects) take 64 KiB blocks, not
  megabytes for a few hundred bytes; a read that follows on from the last
  one fetches ahead, twice as far each time, up to 4 MiB.
- A stored object of up to 4 MiB (a small push's pack, its index or entry
  list) is fetched whole on its first miss.
- An id is looked up in a large index by first reading the block where it
  would lie if ids were spread evenly, which, being hashes, they are: about
  one round trip rather than one for each step of a binary search.
- Independent reads go together, 32 at a time: the client's commits, and the
  trees of one level of a walk. Each tree is used as it arrives and dropped,
  as a level can hold tens of thousands.
- A pack the request has just written is searched before the others.
- Requests that need the same manifest, pack headers or block at once share
  one read of it.
- The manifest is kept, and revalidated by its version with a metadata read,
  so it is read in full only when it has changed.

## Memory

An instance has one memory budget, `GOMEMLIMIT` (`scripts/deploy-gcp` sets it
to 80% of the instance's memory, as Cloud Run counts more than Go's heap),
and everything that could grow is a share of it (`repo.Sizes`), whatever the
size of the repository or the push:

| What | Share | Without a budget |
|---|---|---|
| Block cache, shared (`HETCHY_CACHE_MAX_BYTES`) | 1/4 | 1 GiB |
| Largest object a push may hold (`HETCHY_MAX_OBJECT_BYTES`) | 1/8 | 256 MiB |
| Delta bases kept while indexing a push | 1/8 | 96 MiB |
| Decoded objects, shared | 1/16 | 64 MiB |
| One chunk of a push | 1/16 | 64 MiB |
| Indexing before it spills to the store (`HETCHY_SPILL_BYTES`) | 1/16 | 64 MiB |

**Admission** (`internal/repo/admission.go`). Before it reads the store, a
request reserves what it will hold beside the shared caches: a push or commit
its chunk, spill budget, delta bases and one largest object; a clone, fetch or
API read 16 MiB. It waits up to 30 seconds for room, admitted in turn, and is
otherwise refused as busy, so an instance under too much load refuses some
requests rather than running out of memory and dropping all of them. Fetches
may take all of the room but one push's, so reads never starve a write. Git
does not show the body of a failed pack request, so the refusal travels in
the protocol, where Git prints it: an `ERR` line for a fetch, the error band
for a push.

## Smart HTTP

`/<name>.git/info/refs`, `git-upload-pack` and `git-receive-pack`, for any
number of repositories in one bucket. Upload-pack speaks protocol v2
(`ls-refs`, `fetch`) and, for older clients, v0; it sends the pack in the
first response rather than negotiating over several rounds. Receive-pack
advertises `no-thin`, so every pushed pack is self-contained, along with
`atomic`, `delete-refs`, `report-status` and `side-band-64k`.

Fetch (`repo.Snapshot.PlanFetch`) walks the history itself rather than
through go-git, to support, in protocol v2 and v0 alike:

- **Shallow clones and fetches:** `deepen` (`--depth`), `deepen-relative`
  (`--deepen`), `deepen-since` (`--shallow-since`), `deepen-not`
  (`--shallow-exclude`), and `--unshallow`, reporting the new shallow and
  unshallow commits.
- **Partial clone filters:** `blob:none`, `blob:limit=<n>` and
  `tree:<depth>`. Objects a partial clone later fetches lazily are served
  like any want.
- **Tag following:** `include-tag` (v2 and v0) sends annotated tags whose
  target is in the pack, so `git fetch` picks up new tags.

What the client has is found by painting, as Git's upload-pack does: walking
back from the wants and the client's haves together, newest commit first,
until no commit is wanted only, so an incremental fetch reads about as many
commits as it sends, whatever the history's length (a shallow or deepening
client's history is walked in full, its shallow boundary bounding it). To
exclude what the client has, the walk takes the objects of the commits it
has at the edge of what is sent: a cheap stand-in for its whole history that
can at worst resend an object, never omit one. In v0, a deepening client's
every response starts with the shallow boundary, and its first request, with
no haves, gets that alone, as from Git; v0 advertises
`allow-reachable-sha1-in-want`, so a partial clone can fetch what it lacks.
Push certificates are not supported.

**A full clone** (no haves, no shallow boundary, no depth, no filter) walks
nothing: it sends every object of every listed pack, each once, in stored
order. At worst that includes a few objects no longer reachable, as with
Git's reachability bitmaps, and a single-branch clone receives the other
branches' objects too.

**Progress** goes to the client as Git's own server's does, and Git shows it
as `remote:` lines: `Resolving deltas` and `Writing index` once a push has
been received, `Counting objects` before a clone of several packs. `--quiet`
and `--no-progress` silence it.

**Pack reuse** (`internal/repo/reuse.go`): the pack sent is built from the
stored entries, still compressed, copied from the chunks in stored order,
not by decoding every object and searching for new deltas. A whole object is
copied verbatim; a delta whose base is also sent is copied with only its
base offset rewritten (or verbatim, for a reference delta); a delta whose
base the client has instead is sent as the whole object, decoded and
compressed again, so packs are never thin. An entry's end and CRC come from
the entry list (a binary search by offset). Each copied entry is checked
against the CRC its entry list records, so stored corruption fails the fetch
rather than reaching the client. A clone of a repository pushed in one pack
sends exactly the bytes that were pushed. Deltas stay as good as the
pusher's Git made them; packs are not re-deltified across pushes.

## Push

1. Receive the pack, uploading its chunks as it arrives, and index it; then
   upload the index, the entry list and, last, the descriptor under a fresh
   name, noting the time just before.
2. `Update`: for each command, check the ref still has the client's old value
   (else reject that command, or the whole push if atomic); set the new values
   and prepend the pack to `packs`.

The pack is indexed without ever being held whole on the instance (whose
disk, on Cloud Run, is memory). Hetchy's indexer (`internal/repo/indexer.go`)
reads it in two passes, like Git's `index-pack`:
forward once, hashing whole objects and reading each delta's header, then
over the entries again in pack order, resolving each delta from its base,
keeping recent bases in a bounded cache. The index it writes is Git's own,
byte for byte. (Resolving on several CPUs at once was tried and was no
faster.) It reads through a spool
(`internal/repo/remote.go`): the forward pass reads the request, and every
byte read goes into the chunk being uploaded; the second pass reads what has
arrived, from that chunk while it is still in memory, or from the store by
ranged reads through the block cache. The push's checks (ref targets' types,
non-fast-forward detection) then read the new objects in place from the
chunks, through the same reader.

Nothing the indexer keeps per object stays in memory beyond a budget
(`HETCHY_SPILL_BYTES`; `internal/repo/spill.go`): the first
pass's entries, the base offsets deltas name, and the finished entries
(sorted by offset for the entry list, by id for the index) are held up to
it and beyond it written to the store as numbered parts, sorted in runs and
merged, the classic external sort. The index and entry list are written
from the merged runs as they are uploaded. The base offsets, sorted, are
walked alongside the entries in the second pass, which checks that every
offset delta names an object's offset and tells which objects are bases.
Spilled parts are stored as the chunks of an upload id of their own, never
described, and deleted when the push ends, or by garbage collection if it is
cut off. A push of a few hundred thousand objects never spills. Only
reference deltas are remembered in memory, by their bases' ids, and a pack
may hold at most 262,144 of them: Git sends offset deltas to a server that
accepts them, as this one does. A pack holding an object twice is refused.

Memory is bounded whatever the pack claims (see Memory): one chunk, the
shared block cache, the delta base cache, one object with its delta and
base, and the spill budget, whatever the number of objects. No object may
exceed `HETCHY_MAX_OBJECT_BYTES`: a whole object's size is checked from its
header, and a delta's result size from the delta's own header, before anything is inflated, so a
few bytes of delta claiming a gigabyte are refused, not expanded. The
header's object count is only a capped allocation hint, so a 13-byte push
claiming two billion objects reserves no room for them. Thin packs (a delta
whose base is not in the pack) are refused; receive-pack advertises `no-thin`. The bytes stored are
exactly the bytes received; anything after the pack's checksum is refused.

A push that loses the race to another writer re-checks old values against
fresh state, so concurrent pushes to different refs both succeed and pushes
to the same ref resolve as Git would locally.

## The JSON API

`api/openapi.yaml` is the contract; the tests validate every request and
response they make against it. Repository names travel URL-encoded as one
path segment (`/api/v1/repos/team%2Fproject/commits`). `resolve`, `tree` and
`blob` read from one snapshot, resolving a commit-ish the way Git does
(abbreviated ids must be unambiguous).

### Commits

A request names a repository, a branch, the changes, and optionally the commit
the caller last read (`expected`; `null` means the branch must not exist) and
an idempotency key. A missing repository or branch is created.

1. Read the manifest. If the idempotency key has a record, return its commit.
2. Build the commit from the branch's current head (or `expected`), write its
   objects as a new pack.
3. `Update`, with `fn`:
   - if the idempotency key now has a record, return that commit (a retry
     whose first attempt succeeded, even though the branch has since moved);
   - if `expected` is given and the branch is not at it, refuse with a
     conflict carrying the current head; nothing is written;
   - if the branch moved and no `expected` was given, rebuild the commit on
     the new head (back to 2);
   - otherwise set the branch, prepend the pack, record the key.

Idempotency records expire after `manifest.RecordTTL` (24 hours).

A commit's files travel inside its JSON, or as the parts of a multipart form
after it, each file as it is. A part is staged as it arrives, in memory while
it is small and otherwise in the store, and the commit's pack is written as a
stream, so neither a file nor the request is held whole. Both forms make the
same commit.

## Garbage

Packs written by a push or commit that lost (or crashed before its manifest
write) are never listed. `repo.Repos.GC` deletes them, in an order the model
checks:

1. **List the repository's chunks, then its packs**, and pick the packs whose
   objects are all older than `GCGrace` (two hours), by the store's
   modification times, and the uploads whose chunks no descriptor names and
   are all that old.
2. **Then read the manifest.**
3. **Delete** the picked packs it does not list (chunks first, descriptor
   last, so a collection cut short leaves a descriptor the next one finds),
   and the picked uploads' chunks. Every pack's descriptor is read first,
   and if one is in a newer format, nothing is deleted: where such a pack
   keeps its data is not known, so chunks that look abandoned may be it.

A pack old enough to be picked in step 1 can no longer be listed by anyone,
because requests give up after `MaxUpdate` (ten minutes) from before their
descriptor. So any listing of it happened before step 2, which sees it.
Likewise a chunk that old can no longer be named, because writers give up
after `MaxUpload` (an hour) from their first chunk. The margins absorb clock
skew and a write in flight.
The hazards show what each part prevents: deleting young packs
(`UnsafeGC.cfg`), writers ignoring the deadline (`NoWriterDeadline.cfg`),
reading the manifest first (`GCReadsManifestFirst.cfg`), and uploads
outliving the grace period (`NoRequestDeadline.cfg`). Fresh upload names
matter here too: reusing an old unlisted object of the same content would
list a pack that is already a candidate.

**Consolidation.** Every push adds a pack, so reads consult more of them as
they accumulate. Collection first consolidates a repository listing more than
eight (`repo.Repos.Consolidate`): it writes one pack of every object they
hold, as a full clone is written (every object once, stored entries copied),
streamed into the indexing and upload a push uses, so memory stays bounded;
then one compare-and-swap replaces exactly the packs it read, keeping any
pushed since, and records each as **retired**, with when. A pack at least
four times the size of all the others together (`KeepLargeRatio`) is left
as it is and only the others are merged, into one pack listed ahead of it:
so a large repository settles into one large pack and one small one, and its
large pack is rewritten only once a quarter of its size has been pushed on
top of it, not by every collection. That is the one
way a listed pack becomes unlisted, and an old pack may be retired while a
request that opened before still reads it; so step 3 spares a pack retired
less than `GCGrace` ago (longer than any request lives), and retirement
records are dropped only after it (`specs/PackRetire.tla`; its hazards are
retiring without a record, a grace period shorter than a request, and records
dropped early). If another consolidation got there first, the packs read are
no longer all listed, and nothing is changed. Consolidation does not
re-deltify: deltas stay as their pushes made them.

Collection is safe alongside any traffic and runs on demand:
`POST /api/v1/repos/{repo}/gc`, `POST /api/v1/gc` (every repository), or
`hetchy gc [repo…]`. DEPLOY.md schedules it.

## Recovery

A pack's chunks are the bytes Git sent, and end in a checksum of them all.
Everything else stored of the pack is made from them, so it can be made again.
`internal/repo/recover.go` and `export.go` use that, on the bucket or on a
copy of it in a local directory (`internal/store/dirstore`), with no server
running:

- **`hetchy check`** indexes each listed pack again from its chunks, as when
  it was pushed, and compares the index, entry list, commit graph and
  descriptor it gets with those stored, byte for byte. If the pack does not
  hold together, the descriptor's hashes say which chunk is damaged. Then it
  follows every ref through all its history, looking for each commit and its
  root tree. It writes nothing to the store; what a large pack spills goes to
  a temporary directory.
- **`hetchy rebuild`** checks, and stores again each pack whose chunks are
  whole but whose other files are not. It writes a new pack and puts it in the
  old one's place, exactly as consolidation does with several, so it is safe
  while the repository is in use (`specs/PackRetire.tla`), and the damaged
  pack is collected later.
- **`hetchy export`** writes a bare Git repository: each pack as Git sent it,
  its index, the refs and `HEAD`. It carries on past damage and reports it.

Two things cannot be made again. A lost chunk takes its pack's objects with
it. And only `manifest.json` says where the refs point: the bucket's own soft
delete or versioning is what keeps earlier copies of it (DEPLOY.md, Recovery).

## Differences from Git's server

`internal/difftest` runs the same Git operations against Git's own server
(`git http-backend`, over CGI) and Hetchy, and compares what a user observes:
push results per ref, with each rejection's reason; what `git` tells the
user (errors, warnings, hints, `remote:` lines, less progress, with URLs,
ids and paths normalized); refs as `ls-remote` lists them; the objects a
clone or fetch ends with (and which are missing, for partial clones);
shallow boundaries; and `fsck`. Scenarios cover pushes (new, fast-forward, rejected,
forced, stale leases, deletions, atomic), clones and fetches over protocols v2
and v0, tag following, shallow and partial clones, tags of every kind, many
refs, non-commits on branches, and missing objects or repositories. Commit
dates are fixed, so both servers see identical objects. Differences are bugs,
except these deliberate ones:

- **Repositories exist from their first push** (or API commit). Before that
  Hetchy answers 404; Git's server serves the empty repository `git init`
  made. There is no "create repository" step.
- **HEAD follows the first branch pushed**, as on GitHub; Git's server keeps
  the HEAD `git init` set, which may name a branch never pushed.
- **A missing repository says so**: cloning one adds `remote: hetchy:
  repository "x" does not exist; pushing to it creates it` before Git's own
  "not found", since there is no `git init` to run.
- **A forced update is announced**: Hetchy warns the pusher that commits
  were removed from the branch (see Non-fast-forward detection).
- **A non-commit on a branch** is refused with the reason in the ref's own
  status line, `(branch must point to a commit)`, where Git's server says
  `(failed to update ref)` and gives the reason on a separate line.

Message differences are pinned line by line (`messageDeviations`): any other
change to what `git` shows the user fails the tests.

## Access

One server-wide gate (`internal/auth`): every request
except `/health` must carry a Google-issued OIDC ID token — as the password
of HTTP Basic auth (Git, through a credential helper) or as
`Authorization: Bearer` (the API). Hetchy verifies the signature against
Google's published keys, the issuer (`accounts.google.com`), the audience
(`HETCHY_AUTH_AUDIENCES`), expiry and issue time, and a verified email, then
admits accounts of the Workspace domains in `HETCHY_AUTH_DOMAINS` (by the
`hd` claim) and the accounts in `HETCHY_AUTH_EMAILS`. Google's `idtoken`
package checks signatures and expiry but not the issuer, and also accepts
IAP-signed tokens, so the issuer check is Hetchy's own (tested with an IAP
token). There is no per-repository authorization yet (backlog item 3).
`HETCHY_AUTH` must be set (`google` or `none`) or the server refuses to
start.

**Refusals are cheap**, as anyone on the internet may send requests: one
without a credential, or with a malformed or expired one, is refused before
any store operation, any byte of its body or any signature check
(`TestRefusalsAreCheap`), and refusals are logged at most ten a minute, then
counted.

**Non-fast-forward pushes** (force pushes to a branch) are, by default,
refused once and applied when repeated (`HETCHY_NON_FAST_FORWARD=confirm`):
the first push is refused with what it would do (the branch, the old and new
commits, how many commits it takes off, counted by the same painting walk a
fetch uses) and how to confirm it, and recorded in the manifest as a pending
confirmation for that pusher, ref, old and new commit; the same push again
within a minute is applied and uses the confirmation up. Both the check and
the record are made inside the push's compare-and-swap, so any instance sees
them and a concurrent push cannot slip between (`specs/ForcePushConfirm.tla`;
its hazards are a confirmation shared between pushers, one not used up, and
one checked on arrival instead of inside the update). A push whose old commit
no longer matches is refused as stale, whatever it confirms. `accept`
applies force pushes with a warning; `refuse` refuses them. Every force push
is logged with the ref, old and new commits, commits removed, outcome, and
the pusher's email.

## Git internals

Hetchy reads and writes Git's formats itself, for both object formats: object
ids (`internal/oid`), commits, trees and tags (`internal/gitobj`), packs,
indexes and pack-lines. go-git, whose object ids are of one format fixed when
it is compiled, supplies only object type and file mode names and the
patching of deltas. It is all pure Go, with no cgo and no `git` binary on the
server.
