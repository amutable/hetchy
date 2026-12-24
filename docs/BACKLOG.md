# Backlog

What is planned and not finished. What Hetchy does already is described in
the [README](../README.md), [ARCHITECTURE.md](ARCHITECTURE.md) and
[DEPLOY.md](DEPLOY.md); an item leaves this file when it is done and
documented there.

Each item says why, what to build (with decisions already made), and when
it is done.

| # | Item | Status |
|---|------|--------|
| 1 | [Fetches by a client far behind, on a fresh instance](#1-fetches-by-a-client-far-behind-on-a-fresh-instance) | In progress |
| 2 | [Load test on the deployment, and concurrency set from it](#2-load-test-on-the-deployment-and-concurrency-set-from-it) | Planned |
| 3 | [Real authentication and authorization](#3-real-authentication-and-authorization) | To be designed |
| 4 | [Replica mode: repositories mirrored from GitHub or GitLab](#4-replica-mode-repositories-mirrored-from-github-or-gitlab) | Proposed |
| 5 | [Hard quotas and per-identity limits](#5-hard-quotas-and-per-identity-limits) | Proposed |
| 6 | [GitHub broker: one Amutable GitHub App for every tenant](#6-github-broker-one-amutable-github-app-for-every-tenant) | Proposed |
| 7 | [A Git-native mirror of public repositories](#7-a-git-native-mirror-of-public-repositories) | Proposed |

## Rules for every item

- **JSON APIs have a schema.** Every JSON HTTP endpoint is described in one
  OpenAPI 3.1 document, `api/openapi.yaml`, written before or with the handler
  and kept in the same change. Tests validate each request and response they
  make against it (with `libopenapi-validator`), so the schema cannot drift from
  the server. Errors use one shape across the API.
- **Concurrency follows the model.** Anything that changes a repository goes
  through `manifest.Update` as `specs/ManifestUpdate.tla` describes; a change
  to that protocol changes the spec first, and `task tla` and
  `task tla:hazards` pass.
- **Untrusted input is fuzzed.** Parsers of client input have Go fuzz targets.
- **The storage format changes only on purpose.** A change to what is stored
  raises its version and adds a sample of it
  ([ARCHITECTURE.md](ARCHITECTURE.md#repository-layout), Format versions).
  Before 1.0 it need not migrate or read the format before.

## In progress and planned

### 1. Fetches by a client far behind, on a fresh instance

**Why.** A fetch walks back from the branch's tip to what the client has.
When that lies inside a large pack, on an instance that has read nothing,
each commit once cost a lookup in the pack's index, one round trip after
another: 52 s at ten million objects on Cloud Run. The commit graph beside
each pack now answers the walk in a few reads
([ARCHITECTURE.md](ARCHITECTURE.md#repository-layout)). What is left is to
confirm it on a deployment.

**Done when.** On Cloud Run, at ten million objects, a fetch by a client
whose last commit is 200 commits inside the large pack takes under 5 s on a
fresh instance, alone and 16 at once; warm fetches are no slower.

**Progress.**
- [x] Built, and tested locally: walking a whole history on an instance that
  has read nothing reads no chunk of the pack (`TestWalkReadsNoPack`).
- [x] A first deployed run of `scripts/measure-behind` ran instances out of
  memory: planning kept every tree of a level of its walk. Fixed: each tree
  is used as it arrives and dropped. Locally, at a million objects with
  reads delayed 110 ms: 6.3 s alone on a fresh server, 11.4–12.3 s for 16
  at once, 0.6 s warm, 497 MB resident (1.37 GB before).
- [ ] The deployed run again. If it is still over 5 s, what remains is
  writing the pack: an object whose delta base the client has is sent
  whole, decoded through its chain of bases, one after another.

### 2. Load test on the deployment, and concurrency set from it

**Why.** What keeps an instance up under load (admission by memory,
refusals as busy, room kept for a push) has been tested hard only locally.
On Cloud Run, a read from GCS waits about 110 ms, and the concurrency of 8
and the 4 instances of `scripts/deploy-gcp` are guesses. Cloud Run sends a
request to an instance by its count of requests, not its memory, so one
refused as busy is not moved to an idle instance, and Git does not retry it.

**Scope.**
- `scripts/load-deployed`, on a repository of ten million objects: clones,
  incremental fetches and pushes in proportions like a team's, and a flood
  of unauthenticated requests, from a machine in the service's region.
- At 1 and 2 vCPUs, and at 512 MiB and 1 GiB: how many of each succeed,
  how many are refused as busy, their times, store reads and read waits
  (the access log), instances and peak memory (Cloud Run's metrics).
- From that, set `CONCURRENCY`, `CPU` and `MAX_INSTANCES` in
  `scripts/deploy-gcp`, and the admission's reservations if they prove
  wrong; `DEPLOY.md` states the capacity measured and what it costs.

**Done when.** No instance exceeds its memory; within the stated capacity
nothing is refused, and beyond it requests are refused as busy, never failed
otherwise; the deployment defaults follow from the numbers.

**Progress.**
- [x] A light load on the deployment (1 vCPU, 1 GiB, ten million objects):
  16 fetches, 4 pushes and 1,000 unauthenticated requests at once, all
  succeeded or were refused with 401 as they should be, in 6.1 s.
- [ ] Heavier, until requests are refused, at each size.
- [ ] Defaults set from the numbers.

## Proposed

Not decided, and not in the order of work.

### 3. Real authentication and authorization

**Why.** Today's gate is one for the whole server: Google ID tokens,
admitted by Workspace domain or by account, each able to read and write
every repository. A site without Google, or without the internet, has to run
with no authentication behind a gate of its own.

**Scope.** To decide:
- Permissions by repository, and by what a caller may do.
- Identities other than Google's: any OpenID Connect provider an operator
  trusts, its signing keys given in the configuration, so that it works
  offline.
- SSH, for clients that expect it.

### 4. Replica mode: repositories mirrored from GitHub or GitLab

**Why.** Depends on item 3 for user identities and item 6 for GitHub
credentials.
Customers expose repositories to us read-only (replicate) or
bidirectionally, so the dashboard uses one implementation (Hetchy's Git and
JSON APIs) whether a repository lives here or on GitHub/GitLab (hybrid
gitops/clickops).

**Scope.** Stages, each its own change; the protocol is modelled first.
- **Model** (`specs/`): replica syncs and proxied writes as new actors beside
  pushes and commits. Properties: the replica's refs only ever take values
  the upstream had; a read with freshness 0 sees the upstream's refs as of
  the read; a proxied write is applied locally only after the upstream
  accepted it; idempotent commits stay at-most-once across the upstream push
  (crash after upstream accepts, before the local update).
- **Configuration** in the bucket, `repos/<name>/replica.json`: upstream URL,
  provider, installation or project id, mode (`read-only` or
  `bidirectional`), freshness (a duration, or 0 for every read). No secrets
  in the bucket.
- **Sync on read**: before serving refs (ls-refs, info/refs, the read API),
  if the last sync is older than the freshness, ask the upstream for its refs
  (one ls-refs); if they differ, fetch only what is missing (haves = the
  replica's refs) into a new pack and update the manifest by
  compare-and-swap (refs, packs, synced-at). Concurrent syncs are safe:
  losers' packs are garbage. Requests block on the sync, bounded by a
  timeout, and fail rather than serve stale refs when freshness requires.
- **Proxied push** (bidirectional): receive and index the pack as today, then
  push it upstream with the client's old→new commands, so the upstream's own
  checks (branch protection, non-fast-forward) decide. Only the commands it
  accepts are applied locally, reusing the staged pack; its rejections are
  reported to the client as they came. Read-only replicas refuse pushes.
- **Commit API on replicas**: same path; the commit is recorded as an intent
  (idempotency key → commit) before the upstream push, so a retry re-pushes
  the same commit (a no-op upstream) rather than building a new one.
- **Authentication, keyless where the provider allows**: for GitHub, the
  broker (item 6) holds the App's key and pushes each tenant short-lived
  installation and user tokens; Hetchy holds no key. GitLab has no
  app-installation model, so an OAuth application or group/project access
  tokens, kept in Secret Manager. Webhooks (GitHub App, GitLab) mark a
  replica stale so the next read syncs, cutting latency.
- **Writes carry the user's identity upstream** (decided): proxied pushes and
  API commits use a GitHub App user-to-server token for the Hetchy user
  making them, so the upstream's own permissions, branch protection and audit
  log apply per person (the GitLab equivalent is a per-user OAuth token).
  Each user links their upstream account once, through the provider's OAuth
  flow, from their Hetchy (Google) identity. The tokens expire (GitHub: 8
  hours, refresh tokens 6 months), so the broker (item 6; for GitLab, Hetchy)
  keeps each user's refresh token encrypted with Cloud KMS (never
  plaintext in the bucket) and refreshes on use; refresh tokens rotate,
  so the refresh is a compare-and-swap on the stored token. A write from a
  user with no link, or whose link has lapsed, is refused with a message
  naming the link URL. Syncs (reads) keep using the installation token.

**Done when.** The differential tests pass against a replica whose upstream
is `git http-backend`; a push through a bidirectional replica lands upstream
and locally, and is refused locally when the upstream refuses it; a commit
to the upstream made directly is visible through a freshness-0 replica on
the next read; the model and hazards pass.

### 5. Hard quotas and per-identity limits

**Why.** Trials mean anyone can become a tenant, or many tenants, and
then spend what a tenant may spend: storage, and egress (clones leaving
Google's network cost far more than any request). The deployment's ceiling
on instances and admission by memory keep a service well behaved; this
bounds what an authenticated user, or a tenant however many identities it
has, can spend.

**Scope.**
- **Per-identity limits** (in memory, per instance): concurrent requests
  and a token bucket of bytes per minute, checked at admission (a pack is
  never cut off mid-stream), refused with 429, `Retry-After` and a
  message naming the limit. Per instance, so they multiply by the
  instance count, which the deployment bounds.
- **Stored bytes, exact:** the manifest keeps a running total of its
  packs' sizes, updated in the compare-and-swap that lists a pack and
  lowered by garbage collection. A push is checked after its commands are
  parsed and before its pack is read; Git sends large packs without a
  length, so a push crossing the remaining quota is cut off as it does,
  and its chunks discarded: the sender pays the upload, the bucket only
  up to the quota.
- **Egress per day, a decaying counter in the bucket:** one usage object
  per tenant per day (`usage/<date>.json`); each instance adds up in
  memory and flushes about once a minute by compare-and-swap (far under
  GCS's one write a second per object); checks read today's object
  through a short cache; usage is a sliding window, today plus yesterday
  scaled by the fraction of the day remaining; a lifecycle rule deletes
  days older than two. About 1,440 writes per instance per day, around a
  cent. Overshoot is bounded by maximum instances × a minute of traffic.
  (Object versions with a lifecycle rule were considered: a single
  object takes one write a second, versions must be listed to count, and
  versioning is bucket-wide, keeping every old manifest and pack.)
- **Plans** as environment variables on each tenant's service
  (`HETCHY_QUOTA_STORED_BYTES`, `HETCHY_QUOTA_EGRESS_BYTES_PER_DAY`), a
  tenant having a service of its own.
- **Load tests, deployed:** a trial tenant's pushes and clones stop at
  its quotas with messages saying so.

### 6. GitHub broker: one Amutable GitHub App for every tenant

**Why.** Depends on item 3 for tenant identities, and serves item 4.
Hetchy is deployed per tenant, but there is one Amutable GitHub
App: one private key, one webhook URL, a short list of OAuth callback
URLs. Something shared must hold the key, route GitHub's events to the
right tenant, and get each tenant only its own credentials. That shared
thing is the most privileged component, so it should take in as little
as possible, and credentials should only ever be pushed from it, never
fetched by tenants.

**Scope.** Two services, split by privilege:
- **Ingress** (low privilege; the only part GitHub and browsers reach):
  holds the webhook secret and the OAuth client credentials. It verifies
  webhook signatures and forwards to the tenant's queue only what Hetchy
  needs ("repository X changed"), handles the App's own lifecycle events
  (uninstalled, suspended, repositories added or removed), takes the
  post-install redirect, and binds an installation to a tenant only after
  an OAuth round trip proves the installing user can see that
  installation (an `installation_id` in a URL proves nothing). OAuth
  results for per-user links are published for the minter to store.
- **Minter** (high privilege; no inbound endpoint): the only service
  that may sign with the App's key, which lives in Cloud KMS and never
  leaves it. It pulls requests from Pub/Sub, mints installation tokens
  narrowed to the tenant's repositories and the permission needed (read
  for syncs, write for proxied pushes), and writes them as new versions
  of a secret in the tenant's own project, keeping two versions. It
  stores per-user refresh tokens encrypted with KMS and refreshes them
  by compare-and-swap (GitHub rotates them).
- **Demand, not polling:** one request topic, in the broker's project,
  with one subscription the minter pulls (a subscription per tenant would
  mean a stream per tenant, and discovering new ones). Every tenant's
  service account may publish to it through one binding, to the set of
  service accounts under the tenants folder
  (`principalSet://cloudresourcemanager.googleapis.com/folders/ID/type/ServiceAccount`;
  to verify, else a group provisioning adds each tenant to). A tenant
  needing a token publishes a fixed-shape request naming itself
  ("installation token", or "token for user U"); each renews a one-hour
  lease, and the minter mints while the lease is live and stops when the
  tenant goes quiet. Pub/Sub does not attest who published, and nothing
  needs it to: the request is not load-bearing. What a token covers and
  where it goes come from the minter's bindings for the tenant named, so a
  lost, repeated or forged request, even one naming another tenant, can
  only make that tenant's token late or early, written to that tenant's
  own secret, never wider or misdirected; the minter rate-limits per
  tenant. Verifying the sender would add parsing to the most privileged
  service for nothing, so it does not; the publish grant is limited to
  the tenants folder only so that outsiders cannot cause minting at all.
  Idle tenants cost nothing, and unused per-user links are not
  refreshed, so they lapse as GitHub intends.
- **Tenants** hold permission to publish requests and read their own
  secret, and nothing of GitHub's; tokens stay in memory.
- **A project per tenant**, under one "tenants" folder: the tenant's
  service, service account, bucket and secret all live in its project,
  so every binding a tenant needs is in its own project's policy (no
  per-project service account quota, no central policy growing toward
  its member limit). The minter's write access is one grant on the
  folder, with an IAM condition on the resource name (the `github-token`
  secret), inherited by every tenant project with no per-tenant binding;
  the publish grant on the request topic is one binding to the folder's
  service accounts. A token goes only to the secret in the project of
  the tenant it was minted for, whatever a request claims, so a token
  cannot reach another tenant; services outside the folder cannot
  publish at all. Tenant projects are created and owned by provisioning,
  never by the customer. Workload Identity Federation is not needed
  while tenants run on Google Cloud with Google identities. Per-tenant
  projects also give each tenant's spend exactly (billing export) and
  native budgets and quotas (item 5). Accepted: the billing account's project
  quota is raised, and provisioning holds folder-level permissions.
- **Revocation** is central: on uninstall or suspension the minter stops
  and destroys the tenant's secret versions.
- **App permissions, minimal:** contents read/write, metadata read;
  events: push, installation, installation repositories, repository.

Trade-offs accepted: the first request after a quiet spell waits for a
round trip (publish, pull, mint, write, read: about 1–3 seconds, usually
inside the tenant's cold start); the minter, shared, is what all tenants
trust, so it stays small, signs only through KMS, and logs every token it
mints. One App serves all tenants; keying by App id leaves room for a
customer's dedicated App later.

### 7. A Git-native mirror of public repositories

**Why.** Only Hetchy serves what is in the bucket. So:
- **Reads stop when Hetchy does.** The bucket outlives a bad deploy, a bug
  or a platform outage, but nothing else can serve from it.
- **Every read costs compute.** Smart HTTP spends an instance on each
  request: the thing a flood of clones, or an attacker, exhausts. There is
  no way to put a repository behind a CDN or let many mirrors serve it.

Git's dumb HTTP layout fixes both: a bare repository's files
(`HEAD`, `info/refs`, `objects/info/packs`, `objects/pack/pack-<sha>.idx`
and `.pack`), servable as static objects and readable by `git` alone,
in a format stable for twenty years. Much of it Hetchy already has: each
`.idx` is Git's own v2 index, byte for byte; thin packs are refused,
so every pack is self-contained; and the manifest holds the refs, `HEAD`
and pack list the text files carry. What is missing is each pack as one
object (it is stored as chunks) under Git's name (`pack-<checksum>`,
without the upload id).

**Scope.**
- **A copy, not the canonical layout.** The mirror is written beside the
  repository's state, not instead of it: the bucket's format, the
  manifest protocol and its models (`ManifestUpdate.tla`,
  `PackRetire.tla`) are unchanged. Copying costs a second copy of each
  pack (about $0.02 per GB-month) and settles three things the canonical
  layout cannot: `manifest.json` stays private (its writers, idempotency
  records and confirmations name pushers and ref history); `pack-<checksum>`
  is safe to reuse, since in the mirror the same name always means the
  same bytes (in the canonical layout, upload ids exist so that an
  unlisted earlier upload is never reused, see Garbage); and which
  repositories are public becomes a choice per repository.
- **Only what is marked public** is mirrored, where a CDN or the public can
  read it. Where the mark is kept is to decide (the manifest, or
  configuration beside it).
- **Written after every manifest change, in an order a reader can rely
  on:** packs and their indexes first (each pack joined from its chunks
  in the store, below), then `objects/info/packs`, then `info/refs` and
  `HEAD`. Refs therefore never name an object the mirror lacks. Two
  writers racing could leave the mirror a write behind; the next change
  catches it up, and the writer re-reads the manifest before writing the
  lists so it never writes an older state over a newer one (to model).
  During an outage nobody can push, so the mirror Hetchy last wrote is
  current.
- **Joining chunks in the store.** No bytes come back through the
  instance: GCS compose (32 sources a call, composites composable again,
  no limit on components but the 5 TiB object size) and S3 multipart
  upload from `UploadPartCopy` of each chunk. Both pass a check run
  against fake-gcs-server 1.56.1 and SeaweedFS 4.54 (whole and
  ranged reads across chunk boundaries, more than 32 sources chained, the
  joined object intact after its sources are deleted); fake-gcs-server
  reports no `componentCount` and ignores preconditions on compose, which
  this design does not need. The store interface gains one operation,
  join, with memstore concatenating. GCS composes only within one bucket,
  so a pack is composed in the repository's own and then copied to the
  public one in the store (GCS rewrite, S3 copy).
- **The mirror's own collection.** A pack leaves `objects/info/packs` when
  the manifest drops it, and is deleted only once it has been off the
  list longer than any cache may still serve the old list. A small model
  of its own (`specs/`) checks the publish order and this rule.
- **CDN policy.** Packs and indexes never change: `Cache-Control:
  immutable`. The two lists and `HEAD` either revalidate on every request
  (`max-age=0`; revalidation reaches the bucket, not Hetchy, and the CDN
  collapses concurrent requests) or are invalidated on publish, so an edge
  never pairs new refs with an old pack list.
- **Limits accepted.** Read-only; no shallow or partial clones (dumb HTTP
  has neither); a fetch downloads whole packs, so it matters here
  that consolidation leaves one large stable pack and a few small ones;
  private repositories are not served to the public unless a CDN
  authenticates at its edge (signed cookies, Cloudflare Access), which is
  a separate piece of work.
- **Considered and set aside.** Storing each pack as one object in the
  canonical layout, so nothing is copied: smart reads lose nothing (they
  are ranged reads either way) and pushes can join at the end of the
  forward pass, before the second pass reads anything back, but it
  changes the format, and naming packs `pack-<checksum>` brings back the
  reuse hazard upload ids prevent, a change to the collection model.
  Worth revisiting only if the second copy's storage matters.
  `bundle-uri` and `packfile-uris` move clone bytes to static objects
  too, but keep Hetchy in the path, so they do not serve outages; both are
  also off by default in Git's client.

**Done when.** At least: `git clone` of a published repository, from a
static server with Hetchy stopped, gives the refs and objects a smart clone does (`fsck`
clean, compared as the differential tests compare); a push is visible in
the mirror within seconds; the mirror's model and its hazards pass.
