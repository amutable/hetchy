# Deploying Hetchy

Hetchy is stateless: every instance serves every repository from one bucket,
and any number of instances can run at once. Pick where it runs and which
bucket it uses; the configuration is the same everywhere.

| Variable | Meaning |
|---|---|
| `HETCHY_STORE` | `gcs`, `s3`, or `memory` (testing only: everything is lost on exit). The [recovery](#recovery) commands also take `dir`, a copy of a bucket in a local directory |
| `HETCHY_BUCKET` | The bucket. All repositories live under `repos/` in it. |
| `S3_ENDPOINT` | An S3-compatible service (MinIO, SeaweedFS, Ceph RGW, …); empty for AWS S3 |
| `AWS_REGION` | The S3 region; credentials come from the AWS SDK's usual chain |
| `GCS_ENDPOINT` | A GCS-compatible service's JSON API, by base URL (`https://storage.internal:9100`); empty for Google's |
| `GCS_TOKEN_FILE` | With `GCS_ENDPOINT`: a file holding the bearer token sent with each request, read again whenever it changes, so a renewed token needs no restart |
| `GCS_TOKEN` | With `GCS_ENDPOINT`: the bearer token itself, instead of a file |
| `GOMEMLIMIT` | The memory budget, e.g. `819MiB` on a 1 GiB instance (`scripts/deploy-gcp` sets 80% of `--memory`, as Cloud Run counts memory beyond Go's heap). Go's collector keeps the heap under it, and each memory figure below that is not set is a share of it; without it, the fixed defaults below apply. Hetchy logs the figures in force at startup |
| `HETCHY_CACHE_MAX_BYTES` | Memory for pack indexes and blocks of pack data shared by all requests, evicted least-recently-used first (a quarter of the budget; 1 GiB without one). Hetchy writes nothing to local disk |
| `HETCHY_MAX_API_BODY` | Largest commit API request in bytes (default 32 MiB; raise it on HTTP/2 deployments) |
| `HETCHY_MAX_OBJECT_BYTES` | Largest object (file) a push may contain, in bytes (an eighth of the budget: 102 MiB on a 1 GiB instance at `scripts/deploy-gcp`'s 80%, above GitHub's 100 MiB, and 51 MiB on 512 MiB; 256 MiB without a budget). Indexing holds an object, its delta base and the delta at once, so leave the instance a few times this much memory: for repositories with large files, give the instance more memory rather than raising this alone |
| `HETCHY_SPILL_BYTES` | Memory one push's indexing holds before spilling what it keeps per object to the bucket, in bytes (a sixteenth of the budget; 64 MiB without one). Pushes under a few hundred thousand objects never spill; larger ones cost a few dozen more bucket operations, not memory |
| `HETCHY_NON_FAST_FORWARD` | What becomes of a force push to a branch: `confirm` (the default) refuses it the first time, saying which branch, from and to which commits, and how many commits it would take off, and applies it when the same person pushes the same again within a minute; `accept` applies it with a warning; `refuse` refuses it |
| `HETCHY_DEFAULT_OBJECT_FORMAT` | The object format of repositories created through the API by a commit that names none: `sha256` (the default) or `sha1`. A push creates a repository in the pushed repository's format, whatever this says; existing repositories keep theirs |
| `HETCHY_AUTH` | `google`, or `none` to admit everyone. **Required**: the server will not start without it. |
| `HETCHY_AUTH_AUDIENCES` | ID token audiences accepted (comma-separated): `32555940559.apps.googleusercontent.com` (gcloud, for users) and the service URL (for service accounts) |
| `HETCHY_AUTH_DOMAINS` | Google Workspace domains whose accounts are admitted, by the token's `hd` claim |
| `HETCHY_AUTH_EMAILS` | Individual accounts admitted, such as service accounts (which have no domain) |
| `PORT` | Listening port (standalone server; default 8080) |

Google's GCS uses Application Default Credentials. An S3-compatible store must enforce
`If-Match` and `If-None-Match` on `PutObject` (see
[ARCHITECTURE.md](ARCHITECTURE.md#the-store)); run
`S3_ENDPOINT=… S3_TEST_BUCKET=… go test ./internal/store/s3store/` against it
first.

## Google Cloud Run

The recommended deployment: one Cloud Run service over HTTP/2, one bucket, and
Hetchy itself checking a Google ID token on every request, admitting the
accounts of your Google Workspace domain. Cloud Run's own invoker IAM check is
turned off (`--no-invoker-iam-check`), because Cloud Run reads the same
`Authorization` header Git sends; Hetchy refuses every request without a
valid token from an admitted account, except `/health` (not `/healthz`,
which Cloud Run's front end reserves and answers 404 itself). `/health`
answers `ok` and the build serving (`version …`, the commit
`scripts/deploy-gcp` stamps into the image); every log line carries the
same `version`, and on Cloud Run the `revision`, and each instance logs
once, as `resources`, the CPUs it sees and uses, its container's memory
limit and Go's (`GOMEMLIMIT`). So a log, or a benchmark taken from one,
says what served it.

### Quick path

`scripts/deploy-gcp` does everything below, and is safe to run again (it
creates what is missing and updates the rest). It needs only rootless Podman,
`git` and `curl`, which a stock Fedora Silverblue has, and installs nothing:
without `gcloud` on PATH it runs Google's CLI in Podman (`scripts/gcloud`).
From the repository root:

```sh
scripts/gcloud auth login --no-launch-browser   # once; prints a URL, paste back the code
PROJECT=my-project DOMAIN=example.com scripts/deploy-gcp
```

It builds the image locally with Podman and pushes it to Artifact Registry,
deploys the service, schedules garbage collection, and finishes with three
checks (health 200, anonymous 401, your own token passing). `REGION`
(default `us-central1`), `SERVICE` (`hetchy`) and `BUCKET`
(`$PROJECT-repos`) can be overridden. Then set up Git as in step 4.

Before 1.0, a release may change the bucket's format without a migration; it
then refuses repositories in the old one. To deploy such a release, empty the bucket in the same run: set `EMPTY_BUCKET`
to the bucket's name (`EMPTY_BUCKET=my-project-repos`). It must
name the bucket rather than just be set, so that a run against the wrong
project refuses instead of emptying it. The bucket is emptied once the new
revision serves; every repository is gone, so push them again.

### What gets deployed

```mermaid
flowchart LR
  subgraph clients["Clients"]
    dev["Developer machine<br/>git + credential helper<br/>gcloud (user login)"]
    ci["CI / automation<br/>service account listed in<br/>HETCHY_AUTH_EMAILS"]
  end

  op["Deploying machine (e.g. Silverblue)<br/>scripts/deploy-gcp<br/>podman build + push · gcloud"]

  subgraph google["Google identity"]
    idp["accounts.google.com<br/>issues ID tokens"]
    jwks["www.googleapis.com/oauth2/v3/certs<br/>token signing keys"]
  end

  subgraph project["GCP project · region"]
    ar[("Artifact Registry<br/>repo: hetchy")]
    run["Cloud Run service: hetchy<br/>--use-http2 · --no-invoker-iam-check<br/>runs as SA hetchy<br/>HETCHY_AUTH=google"]
    bucket[("Cloud Storage bucket<br/>my-hetchy<br/>repos/&lt;name&gt;/…")]
    sched["Cloud Scheduler job<br/>hetchy-gc · daily<br/>OIDC token as SA hetchy-gc"]
    logs["Cloud Logging<br/>who did what"]
  end

  dev -- "1 · gcloud auth print-identity-token" --> idp
  ci -- "1 · ID token, audience = service URL" --> idp
  dev -- "2 · HTTPS, Basic auth, password = ID token" --> run
  ci -- "2 · HTTPS, Bearer ID token" --> run
  sched -- "POST /api/v1/gc, Bearer ID token" --> run
  run -- "verify signatures (keys cached)" --> jwks
  run -- "roles/storage.objectUser" --> bucket
  run --> logs
  op -- "podman push image" --> ar
  op -- "gcloud run deploy, scheduler, IAM" --> run
  ar -- "image" --> run
```

A `git push` from a developer, step by step:

```mermaid
sequenceDiagram
  participant G as git
  participant H as credential helper
  participant C as gcloud
  participant R as Cloud Run: hetchy
  participant K as Google's keys
  participant B as bucket
  G->>R: GET /team/project.git/info/refs (no credentials)
  R-->>G: 401, WWW-Authenticate: Basic
  G->>H: get
  H->>C: print-identity-token
  C-->>H: ID token (aud: gcloud, email, hd)
  H-->>G: username=oauth2, password=token
  G->>R: GET …/info/refs, Authorization: Basic (token)
  R->>K: keys (cached by Cache-Control)
  R->>R: signature, issuer, audience, expiry,<br/>verified email, hd ∈ HETCHY_AUTH_DOMAINS
  R->>B: read manifest
  R-->>G: ref advertisement
  G->>R: POST …/git-receive-pack (same token)
  R->>B: upload pack, compare-and-swap manifest
  R-->>G: report-status ok
```

### Resources to verify

| Resource | Name | What to check | Command |
|---|---|---|---|
| Cloud Storage bucket | `my-hetchy` | Uniform bucket-level access; only `hetchy` (and admins) granted on it; soft delete as you intend (default 7 days) | `gcloud storage buckets describe gs://my-hetchy --format='value(uniform_bucket_level_access)'`<br/>`gcloud storage buckets get-iam-policy gs://my-hetchy` |
| Service account | `hetchy@PROJECT.iam.gserviceaccount.com` | Runs the service; on the bucket, `roles/storage.objectUser` and `roles/storage.legacyBucketReader`, and nothing else | `gcloud projects get-iam-policy PROJECT --flatten=bindings --filter='bindings.members:hetchy@'` |
| Artifact Registry repository | `hetchy` (Docker) | Holds the image Cloud Run runs | `gcloud artifacts docker images list REGION-docker.pkg.dev/PROJECT/hetchy` |
| Cloud Run service | `hetchy` | HTTP/2 on; invoker IAM check off; service account `hetchy`; env as below; `--timeout 3600` | `gcloud run services describe hetchy --region REGION` (look for `h2c` port, `run.googleapis.com/invoker-iam-disabled: 'true'`, `serviceAccountName`, `env`) |
| Service account | `hetchy-gc@PROJECT.iam.gserviceaccount.com` | No roles needed; admitted by Hetchy through `HETCHY_AUTH_EMAILS` | `gcloud iam service-accounts describe hetchy-gc@PROJECT.iam.gserviceaccount.com` |
| Cloud Scheduler job | `hetchy-gc` | Daily `POST $URL/api/v1/gc`; OIDC as `hetchy-gc`; audience = the service URL | `gcloud scheduler jobs describe hetchy-gc --location REGION` |
| Hetchy's checks | — | Anonymous requests get 401, outsiders 403, `/health` 200 | `curl -si $URL/api/v1/gc -X POST \| head -1` (expect 401) |

### 0. Tools (stock Fedora Silverblue works)

The deploying machine needs rootless Podman (to build the image), `git`,
`curl` and a shell, which a stock Fedora Silverblue has, and `gcloud`. Nothing
needs installing for that: `scripts/gcloud` runs Google's official CLI image
in rootless Podman, from the checkout. The manual steps below write
`gcloud`; on such a host, define it for the shell session instead:

```sh
gcloud() { "$PWD/scripts/gcloud" "$@"; }   # in the repository root; lasts for this shell
gcloud auth login --no-launch-browser       # prints a URL; paste back the code
gcloud config set project PROJECT
```

Its login and settings live in `~/.config/hetchy-gcloud` (user data, not an
installation; delete the directory to remove every trace). The first call
pulls the image (about a gigabyte); later calls start in a second or so.

### 1. Project setup

```sh
PROJECT=$(gcloud config get-value project)
PROJECT_NUMBER=$(gcloud projects describe $PROJECT --format='value(projectNumber)')
REGION=us-central1
DOMAIN=example.com                       # your Google Workspace domain
URL=https://hetchy-$PROJECT_NUMBER.$REGION.run.app   # the service's deterministic URL

gcloud services enable run.googleapis.com artifactregistry.googleapis.com \
  cloudscheduler.googleapis.com storage.googleapis.com iam.googleapis.com

gcloud storage buckets create gs://my-hetchy --location=$REGION \
  --uniform-bucket-level-access

gcloud iam service-accounts create hetchy
gcloud storage buckets add-iam-policy-binding gs://my-hetchy \
  --member=serviceAccount:hetchy@$PROJECT.iam.gserviceaccount.com \
  --role=roles/storage.objectUser
gcloud storage buckets add-iam-policy-binding gs://my-hetchy \
  --member=serviceAccount:hetchy@$PROJECT.iam.gserviceaccount.com \
  --role=roles/storage.legacyBucketReader

gcloud iam service-accounts create hetchy-gc

gcloud artifacts repositories create hetchy --repository-format=docker \
  --location=$REGION
```

`roles/storage.objectUser` is enough: Hetchy reads, creates, overwrites
(conditionally) and deletes objects, and never manages the bucket.
`roles/storage.legacyBucketReader` adds read-only access to bucket settings, so
Hetchy can log at startup whether soft delete is on (below); without it,
Hetchy logs that it could not tell, and works as before.

### Soft delete

New GCS buckets keep deleted and replaced objects for 7 days by default
(soft delete), billed as ordinary storage. Hetchy creates both: garbage
collection deletes unlisted packs, and every push or commit replaces the
repository's small `manifest.json`. Hetchy logs the bucket's setting when it
starts (`bucket soft delete is on: … kept, and billed, for 168h0m0s`).

Until Hetchy is proven for you, **keep it on**: it is the way back from a bug in
garbage collection or the update protocol, since a deleted pack or an
overwritten manifest can be restored for a week. The cost is a week's storage
of whatever was deleted, which is small unless large pushes keep losing races.

```sh
gcloud storage buckets describe gs://my-hetchy --format='value(soft_delete_policy)'
gcloud storage ls --soft-deleted gs://my-hetchy/repos/team/project/   # what could be restored
gcloud storage restore gs://my-hetchy/repos/team/project/manifest.json#GENERATION
```

Once Hetchy has proven itself, shorten or drop it (the retention is either
off or 7 to 90 days):

```sh
gcloud storage buckets update gs://my-hetchy --clear-soft-delete             # off
gcloud storage buckets update gs://my-hetchy --soft-delete-duration=7d       # back on
```

On S3, the counterpart is bucket versioning, which keeps old versions until a
lifecycle rule expires them; Hetchy logs whether it is on (it needs
`s3:GetBucketVersioning` to tell). Hetchy needs neither.

### 2. Build and deploy

The environment goes in a file: the audience list contains a comma, which
`--set-env-vars` would split on.

```sh
cat > hetchy.env.yaml <<EOF
HETCHY_STORE: gcs
HETCHY_BUCKET: my-hetchy
HETCHY_AUTH: google
HETCHY_AUTH_AUDIENCES: "32555940559.apps.googleusercontent.com,$URL"
HETCHY_AUTH_DOMAINS: "$DOMAIN"
HETCHY_AUTH_EMAILS: "hetchy-gc@$PROJECT.iam.gserviceaccount.com"
HETCHY_MAX_API_BODY: "1073741824"
GOMEMLIMIT: 819MiB
EOF

IMAGE=$REGION-docker.pkg.dev/$PROJECT/hetchy/hetchy:v1
podman build -f Containerfile --build-arg VERSION=v1 -t $IMAGE .
gcloud auth print-access-token | podman login -u oauth2accesstoken --password-stdin $REGION-docker.pkg.dev
podman push $IMAGE
# or, building remotely instead (needs Cloud Build enabled and its service
# account allowed to write to the repository):
#   gcloud builds submit --config cloudbuild.yaml --substitutions=_IMAGE=$IMAGE,_VERSION=v1

gcloud run deploy hetchy \
  --image $IMAGE \
  --region $REGION \
  --use-http2 \
  --no-invoker-iam-check \
  --service-account hetchy@$PROJECT.iam.gserviceaccount.com \
  --env-vars-file hetchy.env.yaml \
  --memory 1Gi --cpu 1 --concurrency 8 --max-instances 4 --timeout 3600

gcloud run services describe hetchy --region $REGION --format='value(status.url)'
```

- **Audiences.** `32555940559.apps.googleusercontent.com` is the gcloud CLI's
  OAuth client: the audience of the ID tokens `gcloud auth
  print-identity-token` prints for a signed-in user. Service accounts mint
  tokens for an audience of their choosing; Hetchy accepts the service URL.
  Cloud Run gives a service two URLs (the deterministic
  `hetchy-PROJECT_NUMBER.REGION.run.app` and a hashed one, which `describe`
  prints); service accounts must use the one listed, or list both.
- **Who is admitted.** Accounts whose token's `hd` (hosted domain) claim is
  in `HETCHY_AUTH_DOMAINS` — that is, accounts managed by your Google
  Workspace — plus the accounts in `HETCHY_AUTH_EMAILS`. An email address
  merely ending in `@example.com` is not enough: an unmanaged consumer Google
  account can carry a company address and has no `hd`.
- **`--no-invoker-iam-check`** makes the service reachable without Cloud
  Run's IAM check (Google's recommended way to make a service public, and the
  one that works under the "domain restricted sharing" organization policy).
  Hetchy is then the only gate; it refuses to start unless `HETCHY_AUTH` is
  set.
- `--use-http2` makes Cloud Run talk h2c to the container, which lifts the
  32 MiB HTTP/1 request cap. Clients still connect with ordinary HTTPS.
- `HETCHY_MAX_API_BODY` raises the commit API's own body limit (default
  32 MiB). Pushes have no limit of their own beyond 2 GiB.
- Hetchy holds no pack whole, in memory or on disk: pushes are indexed as they
  stream into the bucket, reads are ranged reads of the chunks, and what a
  push keeps per object beyond its spill budget goes to the bucket, so no
  repository's size bounds the memory it needs. `--memory 1Gi` (the
  script's default, `MEMORY_MIB`) takes objects up to 102 MiB, above
  GitHub's 100 MiB limit; `--memory 512Mi` (`MEMORY_MIB=512`) is the
  smallest that works, for any number of objects, with objects up to
  51 MiB. `GOMEMLIMIT` at 80% of it sizes everything else. Give a
  service whose repositories hold larger files more memory: the largest
  object it takes grows with it.
  `--concurrency 8` (`CONCURRENCY`) keeps an instance's requests within its
  memory, and Hetchy checks it besides: a clone, fetch, push or commit
  reserves its expected peak from the budget before it reads anything
  (a push the most: its chunk, spill budget, delta bases and one largest
  object; a clone or fetch 16 MiB, the caches being shared by all
  requests), waits in turn up to 30 seconds for room, and is otherwise
  refused,
  with `Retry-After` and a message Git shows the user ("remote error:
  hetchy: this server is busy …"), so an instance under too much load
  refuses some requests rather than running out of memory and dropping
  all of them. Each refusal is logged as a warning.
- `--max-instances 4` (`MAX_INSTANCES`) bounds what any load can cost in
  compute, an attack included: with no gate in front of Hetchy, anyone can
  send requests, and Cloud Run would otherwise start instances to meet
  them. At Cloud Run's request-based prices in its cheaper regions (about
  $0.000024 per vCPU-second and $0.0000025 per GiB-second; check the
  current prices), four instances of 1 vCPU and 1 GiB busy all the time
  cost about $0.38 an hour, $9 a day: that is the worst case. Requests
  beyond what the instances serve wait, then fail with 429; they never
  start a fifth. Egress (data sent out of Google's network, mostly clones)
  and storage are not bounded by this.
- **Seeing spend.** Each request's access-log line (`msg: request`) says
  what it cost: `bytes_in`, `bytes_out` (egress, for clones), wall time
  (`duration_ms`), and its bucket operations by billing class
  (`store_reads`; `store_writes` and `store_lists`, which cost about ten
  times a read; `store_deletes`) with `store_bytes_read` and
  `store_bytes_written`, under the caller's `email`. Refused requests never
  reach it: refusals of bad credentials are logged as warnings, ten a
  minute one by one and then a count; the 401 that starts every Git
  request, at debug.
- `--timeout 3600` (the maximum) lets a slow client finish a large push.

### 3. Garbage collection

Pushes and commits that lose a race leave unlisted packs behind; collect them
daily. The scheduler calls the service as `hetchy-gc`, which Hetchy admits by
email. (Creating the job needs `iam.serviceAccounts.actAs` on `hetchy-gc`,
part of `roles/iam.serviceAccountUser`.)

```sh
gcloud scheduler jobs create http hetchy-gc --location $REGION \
  --schedule='17 3 * * *' --http-method=POST --uri="$URL/api/v1/gc" \
  --oidc-service-account-email=hetchy-gc@$PROJECT.iam.gserviceaccount.com \
  --oidc-token-audience="$URL" --attempt-deadline=30m
```

For a bucket with very many repositories, run `hetchy gc` as a Cloud Run job
from the same image instead (`--args=gc`), which has no request timeout.

### 4. Set up Git (each developer, once)

Developers need no Hetchy checkout, only Git, and either the [Google Cloud
CLI](https://cloud.google.com/sdk/docs/install) (`gcloud`) or Podman, to run
Google's own `gcloud` image without installing anything. Only Git's
configuration changes.

**Sign in** with an account of the admitted domain, once:

```sh
GCLOUD=gcloud
# or, without the Google Cloud CLI, Google's image in Podman:
mkdir -p ~/.config/hetchy-gcloud
GCLOUD="podman run --rm -i --security-opt label=disable -v $HOME/.config/hetchy-gcloud:/root/.config/gcloud gcr.io/google.com/cloudsdktool/google-cloud-cli:stable gcloud"

$GCLOUD auth login --no-launch-browser
```

**Give Git a credential helper** that answers with a Google ID token from
`gcloud`, which proves to Hetchy who the developer is. Set `HOST` to the
service's URL. Paste the rest as it is, in the shell where `GCLOUD` is set:
the single quotes keep the shell from expanding anything but `$GCLOUD`.

```sh
HOST=https://hetchy-PROJECT_NUMBER.REGION.run.app
git config --global --replace-all credential.$HOST.helper ''   # no other helper stores the token
git config --global --add credential.$HOST.helper '!f() { c=${XDG_RUNTIME_DIR:-$HOME/.cache}/hetchy-token; case $1 in erase) rm -f "$c";; get) [ -n "$(find "$c" -mmin -50 2>/dev/null)" ] || (umask 077; mkdir -p "${c%/*}"; '"$GCLOUD"' auth print-identity-token >"$c.new" && mv "$c.new" "$c") || exit 1; echo username=oauth2; echo "password=$(cat "$c")";; esac; }; f'
```

The empty first `helper` keeps other helpers (a keychain) from storing the
token, which expires within an hour. The helper keeps it for 50 minutes in
`$XDG_RUNTIME_DIR` (readable only by you), so `gcloud`, which takes about
two seconds through Podman, runs once in that time rather than for every
Git command; if Hetchy refuses it, Git tells the helper, which fetches a
new one next time. To check what Hetchy will see:

```sh
gcloud auth print-identity-token | cut -d. -f2 | base64 -d 2>/dev/null; echo
# expect "aud":"32555940559.apps.googleusercontent.com", your "email",
# "email_verified":true, and "hd":"<your domain>"
```

API clients send the same token as `Authorization: Bearer <token>`.

**CI and other automation** use a service account listed in
`HETCHY_AUTH_EMAILS`, minting a token for the service URL: on Google Cloud,
from the metadata server
(`curl -H Metadata-Flavor:Google "http://metadata/computeMetadata/v1/instance/service-accounts/default/identity?audience=$URL&format=full"`;
`format=full` includes the email); elsewhere,
`gcloud auth print-identity-token --impersonate-service-account=SA --audiences=$URL --include-email`.

**Another Cloud Run service** calls the API, or uses Git, as the service
account it runs as, with no key to keep:

1. Give it a service account of its own (`gcloud run deploy …
   --service-account`), not the project's default one, which every workload
   without its own shares. The account needs no IAM role for Hetchy.
2. Admit it: `ALLOW_EMAILS=name@project.iam.gserviceaccount.com` in each
   run of `scripts/deploy-gcp`, or in `HETCHY_AUTH_EMAILS`.
3. Have it ask the metadata server for a token, as above. The audience must
   be Hetchy's URL exactly as `HETCHY_AUTH_AUDIENCES` lists it, with no
   path or trailing slash. Tokens last an hour. Google's libraries fetch
   and renew them; in Go:

   ```go
   client, err := idtoken.NewClient(ctx, hetchyURL) // google.golang.org/api/idtoken
   resp, err := client.Post(hetchyURL+"/api/v1/repos/team%2Fconfig/commits", "application/json", body)
   ```

Every admitted account can read and write every repository, and collect
garbage: there are no permissions by repository yet (backlog item 3).

### Alternative: a Cloud Run function (pushes under 32 MiB)

The module root is also a Cloud Run function (`function.go`, entry point
`Hetchy`), configured by the same environment file. Its server (Google's
Functions Framework) speaks only HTTP/1, so Cloud Run caps each request at
32 MiB: a larger push fails with HTTP 413.

```sh
gcloud run deploy hetchy \
  --source . --function Hetchy --base-image go127 \
  --region $REGION --no-invoker-iam-check \
  --service-account hetchy@$PROJECT.iam.gserviceaccount.com \
  --env-vars-file hetchy.env.yaml \
  --memory 1Gi --concurrency 8 --timeout 3600
```

## Recovery

Three commands of the `hetchy` program check and repair what is stored, or
get it out, with no server running. They take the same settings as the server
(`HETCHY_STORE`, `HETCHY_BUCKET` and the store's credentials), or a copy of a
bucket in a local directory, with `HETCHY_STORE=dir` and `HETCHY_BUCKET` its
path:

```sh
hetchy check [repo…]       # every repository, if none is named; changes nothing
hetchy rebuild [repo…]     # check, and repair what can be
hetchy export repo dir     # write one out as a bare Git repository
```

Each prints a JSON report for each repository and fails if it leaves a
problem. `check` needs only to read the bucket. It reads every pack through,
and needs local disk for temporary files, 100 to 150 bytes for each object of
the largest pack (`TMPDIR` says where; in the container image, mount one on
`/tmp`). A repository of a million objects takes about 25 seconds, beside the
store's own time.

| What is lost or damaged | What to do |
|---|---|
| A pack's index, entry list, commit graph or descriptor | `hetchy rebuild`, even while the repository is in use |
| A chunk of a pack (`chunks/…`) | Restore that object: `check` names it. Nothing else can make it again |
| `manifest.json` | Restore it (Soft delete, above): it alone says where branches and tags point |
| Hetchy itself, or trust in it | `hetchy export`, then `git fsck` and `git clone` on what it writes |

**A backup** is a copy of the bucket. Copy the manifests first, and then the
rest: a pack stays for two hours after its manifest stops listing it, so
everything the copied manifests list is still there to copy. The other way
round, a push in between leaves the copy a manifest naming a pack it lacks.

```sh
gcloud storage rsync --recursive --exclude='^(?!.*manifest\.json$).*$' gs://my-hetchy /backup/hetchy
gcloud storage rsync --recursive --exclude='.*manifest\.json$' gs://my-hetchy /backup/hetchy
HETCHY_STORE=dir HETCHY_BUCKET=/backup/hetchy hetchy check
```

If the second copy takes more than two hours, run both again: only what is
new is copied. Check a backup when it is made, and try restoring from it
before relying on it.

## GCS Rapid Cache (formerly Anywhere Cache)

[Rapid Cache](https://docs.cloud.google.com/storage/docs/anywhere-cache) is a
zonal, SSD-backed read cache in front of a bucket. Google describes its data
as strongly consistent, and object metadata is never cached, so Hetchy needs
no changes to use it.

It suits packs: they are immutable, read again and again by clones and
fetches, and fetched in ranges that the cache keeps in 2 MiB chunks. The
manifest is small and changes on every push, so it gains little, but it is
also safe.

- **Zones.** A cache serves only clients in its own zone. Cloud Run spreads
  instances across a region's zones, so create a cache in each zone of the
  region the service runs in, or the uncached zones read the bucket directly.
- **Admission.** By default data enters the cache on first read. Packs are
  written once and read soon after (the pushing client's teammates fetch
  them), so ingest-on-write (`--enable-ingest-on-write`) can help a busy
  server; for a quiet one, first-read admission costs nothing extra.
- **TTL.** 24 hours to 7 days, renewed by each read; 7 days suits packs.
- **Cost.** You pay for ingestion, cache storage and cache reads; cached reads
  are cheaper than bucket reads, and an unused cache costs nothing. It pays
  off when the same packs are read many times, as in CI fleets cloning the
  same repositories.

```sh
# One cache per zone of the service's region; add --enable-ingest-on-write
# to cache every pack as it is pushed.
gcloud storage buckets anywhere-caches create gs://my-hetchy \
  us-central1-a us-central1-b us-central1-c us-central1-f \
  --ttl=7d
```

Every instance also keeps its own in-memory cache of pack indexes and blocks,
so Rapid Cache matters most when instances are many, short-lived, or cold.

## Other clouds and on-prem

Run the published image anywhere ([what is in
it](../README.md#the-container-image)). `HETCHY_AUTH=none` admits everyone
who can reach it, so put it behind a gate of your own:

```sh
podman run --read-only --cap-drop=ALL -p 127.0.0.1:8080:8080 \
  -e HETCHY_STORE=s3 -e HETCHY_BUCKET=git \
  -e S3_ENDPOINT=https://minio.internal:9000 \
  -e AWS_ACCESS_KEY_ID=… -e AWS_SECRET_ACCESS_KEY=… -e AWS_REGION=us-east-1 \
  -e HETCHY_AUTH=none \
  ghcr.io/amutable/hetchy
```

For an air-gapped site, carry it over as a file, both architectures
included: `skopeo copy --all docker://ghcr.io/amutable/hetchy:VERSION
oci-archive:hetchy.tar`. Or build it from the root `Containerfile`
(`podman build -t hetchy .`).

Or run the binary from a release (`hetchy-<os>-<arch>`) with the same
variables. Put TLS in front of it (a load balancer or reverse proxy); Hetchy
serves plain HTTP/1 and h2c.

On AWS, use an S3 bucket in the service's region and an IAM role allowing
`s3:GetObject`, `s3:PutObject`, `s3:DeleteObject` and `s3:ListBucket` on it.

On-prem, the store may speak S3 (`HETCHY_STORE=s3`, `S3_ENDPOINT`), or GCS's
JSON API (`HETCHY_STORE=gcs`, `GCS_ENDPOINT`). For GCS, give the store's
bearer token as a file, `GCS_TOKEN_FILE`, if it expires: Hetchy reads the
file again whenever it changes, so whatever renews it need not restart
Hetchy. The credentials need to read, write, list and delete objects in the
one bucket. `HETCHY_AUTH=google` needs Google's token-signing keys from the
internet, so an air-gapped site runs with `HETCHY_AUTH=none` behind a gate
of its own until Hetchy has authentication that works offline (backlog item
3).
