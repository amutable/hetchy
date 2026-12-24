--------------------------- MODULE ManifestUpdate ---------------------------
(***************************************************************************)
(* The repository manifest protocol of docs/ARCHITECTURE.md, as            *)
(* internal/manifest and internal/repo implement it.                       *)
(*                                                                         *)
(* One repository, one branch. Its state is a single manifest object,      *)
(* replaced only by a conditional write on its version. Actors:            *)
(*                                                                         *)
(*  - Commit API requests. Each caller sends one logical request with an   *)
(*    idempotency key (the caller's id) and, if conditional, the head it   *)
(*    read. A caller that times out or loses the response sends the same   *)
(*    request again, possibly while the first is still running: every      *)
(*    try is a separate server request, concurrent with the others.        *)
(*  - Pushes (git push): move the branch from the old value they read.     *)
(*  - The garbage collector: deletes what the manifest does not list.      *)
(*                                                                         *)
(* Every attempt uploads its own pack, under a name no other upload uses:  *)
(* NChunks chunk objects, one at a time, then a small descriptor naming    *)
(* them, and only then its conditional manifest write, which lists the     *)
(* descriptor. A write that lands may be reported as failed (a lost        *)
(* response, or a client library retry refused by its own success); the    *)
(* writer then reads back and retries, as manifest.Update does. A request  *)
(* may also be cut off at any point (TimeOut: the platform's request       *)
(* timeout, or a crash).                                                   *)
(*                                                                         *)
(* Time is abstracted to events:                                           *)
(*  - Expire(pk): the descriptor is older than the request deadline        *)
(*    (manifest.MaxUpdate, from the descriptor's write). After it, a       *)
(*    writer that has not yet listed the pack refuses to (WriterDeadline), *)
(*    and the collector may treat it as old (GCAgeCheck; its grace period, *)
(*    manifest.GCGrace, is far longer than the deadline, which absorbs     *)
(*    clock skew and the time a write is in flight).                       *)
(*  - ChunkExpire(c): a chunk is older than the grace period. With         *)
(*    RequestDeadline, no upload outlives the grace period: a writer whose *)
(*    first chunk is older than manifest.MaxUpload (an hour, far less than *)
(*    the grace period) gives up instead of writing the descriptor, so a   *)
(*    chunk can be old only once the request uploading it has stopped.     *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Callers,          \* commit API callers; each one's id is its idempotency key
    Pushers,          \* git push clients
    MaxTries,         \* requests each caller may send for its one change
    MaxAttempts,      \* packs each request may upload (bounds the model)
    NChunks,          \* chunks per pack
    CheckIdempotency, \* fn refuses to reapply a key it finds recorded
    RecentWriters,    \* the manifest keeps recent writer ids, not just the last
    GC,               \* the collector runs (and packs and chunks age)
    GCAgeCheck,       \* the collector deletes only what is past its age limit
    WriterDeadline,   \* writers refuse to list a pack past the deadline
    ScanFirst,        \* the collector finds old objects before reading the manifest
    RequestDeadline   \* no request outlives the grace period

ASSUME {CheckIdempotency, RecentWriters, GC, GCAgeCheck, WriterDeadline,
        ScanFirst, RequestDeadline} \subseteq BOOLEAN
ASSUME NChunks \in Nat \ {0}

(* Recent writer ids and idempotency records expire in the implementation; *)
(* the model keeps them all, which is faithful as long as every request    *)
(* ends (its deadline) before the ids and records it wrote expire.         *)

None == <<>>   \* no commit; a tuple, so it compares with pack ids

ApiReqs  == Callers \X (1..MaxTries)   \* <<caller, try>>
PushReqs == Pushers \X {1}
Writers  == ApiReqs \cup PushReqs
Packs    == Writers \X (1..MaxAttempts) \* a pack (descriptor), and its commit
Chunks   == Packs \X (1..NChunks)

Owner(w) == w[1]
PackOf(c) == c[1]
ChunksOf(pk) == {pk} \X (1..NChunks)

VARIABLES
    manifest,  \* [ver, writers, ref, packs, idem]
    stored,    \* descriptors present in the bucket
    chunks,    \* chunks present in the bucket
    expired,   \* descriptors older than the request deadline
    chunkOld,  \* chunks older than the grace period
    pc,        \* each request's step
    att,       \* attempts (packs) each request has used
    loc,       \* per request: version read, base, own pack, old ref, chunks uploaded
    expected,  \* per caller: the head it read (sent if conditional)
    cond,      \* per caller: whether its request is conditional
    result,    \* per request: what it answered
    applied,   \* <<request, pack>> for every write that set the branch
    gcPhase,   \* the collector's step
    gcCand,    \* old descriptors it may delete
    gcChunks,  \* old chunks, of no descriptor, it may delete
    gcView     \* the packs the manifest listed when it read it

bucket  == <<stored, chunks>>
ages    == <<expired, chunkOld>>
reqVars == <<pc, att, loc, expected, cond, result, applied>>
gcVars  == <<gcPhase, gcCand, gcChunks, gcView>>
vars    == <<manifest, bucket, ages, reqVars, gcVars>>

Steps == {"idle", "begin", "upload", "chunk", "load", "write", "verify", "done"}
Results == {"pending", "ok", "conflict", "rejected", "error"}
GCPhases == {"idle", "scanned", "viewed", "ready"}

TypeOK ==
    /\ manifest \in [ver: Nat, writers: SUBSET Packs, ref: Packs \cup {None},
                     packs: SUBSET Packs, idem: [Callers -> Packs \cup {None}]]
    /\ stored \subseteq Packs
    /\ chunks \subseteq Chunks
    /\ expired \subseteq Packs
    /\ chunkOld \subseteq Chunks
    /\ pc \in [Writers -> Steps]
    /\ att \in [Writers -> 0..MaxAttempts]
    /\ cond \in [Callers -> BOOLEAN]
    /\ result \in [Writers -> Results]
    /\ applied \subseteq (Writers \X Packs)
    /\ gcPhase \in GCPhases
    /\ gcCand \subseteq Packs
    /\ gcChunks \subseteq Chunks
    /\ gcView \subseteq Packs

Init ==
    /\ manifest = [ver |-> 0, writers |-> {}, ref |-> None, packs |-> {},
                   idem |-> [c \in Callers |-> None]]
    /\ stored = {}
    /\ chunks = {}
    /\ expired = {}
    /\ chunkOld = {}
    /\ pc = [w \in Writers |-> "idle"]
    /\ att = [w \in Writers |-> 0]
    /\ loc = [w \in Writers |-> [ver |-> 0, base |-> None, pack |-> None, old |-> None, n |-> 0]]
    /\ expected = [c \in Callers |-> None]
    /\ cond \in [Callers -> BOOLEAN]
    /\ result = [w \in Writers |-> "pending"]
    /\ applied = {}
    /\ gcPhase = "idle"
    /\ gcCand = {}
    /\ gcChunks = {}
    /\ gcView = {}

Goto(w, s) == pc' = [pc EXCEPT ![w] = s]
Finish(w, r) == /\ pc' = [pc EXCEPT ![w] = "done"]
                /\ result' = [result EXCEPT ![w] = r]

Live == {"begin", "upload", "chunk", "load", "write", "verify"}

-----------------------------------------------------------------------------
(* Requests                                                                *)

(* A caller reads the branch, then sends its request.                      *)
CallerSend(c) ==
    /\ pc[<<c, 1>>] = "idle"
    /\ expected' = [expected EXCEPT ![c] = manifest.ref]
    /\ Goto(<<c, 1>>, "begin")
    /\ UNCHANGED <<manifest, bucket, ages, att, loc, cond, result, applied, gcVars>>

(* It sends the same request again, whatever became of the last one: it   *)
(* may still be running, have answered into a lost response, or failed.   *)
CallerResend(c, i) ==
    /\ i > 1
    /\ pc[<<c, i>>] = "idle"
    /\ pc[<<c, i - 1>>] # "idle"
    /\ result[<<c, i - 1>>] \in {"pending", "ok", "error"}
    /\ Goto(<<c, i>>, "begin")
    /\ UNCHANGED <<manifest, bucket, ages, att, loc, expected, cond, result, applied, gcVars>>

(* The server takes a request: answer a recorded key, else build on the    *)
(* head the caller expects, or the current head.                           *)
ApiBegin(r) ==
    /\ pc[r] = "begin"
    /\ IF manifest.idem[Owner(r)] # None
         THEN Finish(r, "ok") /\ UNCHANGED loc
         ELSE /\ loc' = [loc EXCEPT ![r].base =
                           IF cond[Owner(r)] THEN expected[Owner(r)] ELSE manifest.ref]
              /\ Goto(r, "upload") /\ UNCHANGED result
    /\ UNCHANGED <<manifest, bucket, ages, att, expected, cond, applied, gcVars>>

PushBegin(p) ==
    /\ pc[p] = "idle"
    /\ loc' = [loc EXCEPT ![p].old = manifest.ref]
    /\ Goto(p, "upload")
    /\ UNCHANGED <<manifest, bucket, ages, att, expected, cond, result, applied, gcVars>>

(* Start a new pack, under a name of its own, for this attempt. Out of     *)
(* attempts: give up.                                                      *)
Upload(w) ==
    /\ pc[w] = "upload"
    /\ IF att[w] < MaxAttempts
         THEN /\ att' = [att EXCEPT ![w] = @ + 1]
              /\ loc' = [loc EXCEPT ![w].pack = <<w, att[w] + 1>>, ![w].n = 0]
              /\ Goto(w, "chunk") /\ UNCHANGED result
         ELSE Finish(w, "error") /\ UNCHANGED <<att, loc>>
    /\ UNCHANGED <<manifest, bucket, ages, expected, cond, applied, gcVars>>

(* Upload the next chunk; after the last, write the descriptor.            *)
Chunk(w) ==
    /\ pc[w] = "chunk"
    /\ IF loc[w].n < NChunks
         THEN /\ chunks' = chunks \cup {<<loc[w].pack, loc[w].n + 1>>}
              /\ loc' = [loc EXCEPT ![w].n = @ + 1]
              /\ UNCHANGED <<stored, pc>>
         ELSE /\ stored' = stored \cup {loc[w].pack}
              /\ Goto(w, "load")
              /\ UNCHANGED <<chunks, loc>>
    /\ UNCHANGED <<manifest, ages, att, expected, cond, result, applied, gcVars>>

(* manifest.Update: read the manifest and run fn against it.               *)
ApiLoad(r) ==
    LET c == Owner(r) IN
    /\ pc[r] = "load"
    /\ CASE CheckIdempotency /\ manifest.idem[c] # None ->
              Finish(r, "ok") /\ UNCHANGED loc      \* this change already landed
         [] cond[c] /\ manifest.ref # expected[c] ->
              Finish(r, "conflict") /\ UNCHANGED loc \* branch moved: write nothing
         [] ~cond[c] /\ manifest.ref # loc[r].base ->
              /\ loc' = [loc EXCEPT ![r].base = manifest.ref]
              /\ Goto(r, "upload")                  \* rebuild on the new head
              /\ UNCHANGED result
         [] OTHER ->
              /\ loc' = [loc EXCEPT ![r].ver = manifest.ver]
              /\ Goto(r, "write") /\ UNCHANGED result
    /\ UNCHANGED <<manifest, bucket, ages, att, expected, cond, applied, gcVars>>

PushLoad(p) ==
    /\ pc[p] = "load"
    /\ loc' = [loc EXCEPT ![p].ver = manifest.ver]
    /\ CASE manifest.ref # loc[p].old -> Finish(p, "rejected")
         [] OTHER -> Goto(p, "write") /\ UNCHANGED result
    /\ UNCHANGED <<manifest, bucket, ages, att, expected, cond, applied, gcVars>>

(* The conditional write, refused past the deadline. If it lands, its      *)
(* acknowledgement may be lost.                                            *)
Write(w) ==
    /\ pc[w] = "write"
    /\ CASE WriterDeadline /\ loc[w].pack \in expired ->
              /\ Finish(w, "error")                 \* manifest.ErrTooSlow
              /\ UNCHANGED <<manifest, applied>>
         [] manifest.ver = loc[w].ver ->
              /\ manifest' = [ver     |-> manifest.ver + 1,
                              writers |-> IF RecentWriters
                                            THEN manifest.writers \cup {loc[w].pack}
                                            ELSE {loc[w].pack},
                              ref     |-> loc[w].pack,
                              packs   |-> manifest.packs \cup {loc[w].pack},
                              idem    |-> IF w \in ApiReqs
                                            THEN [manifest.idem EXCEPT ![Owner(w)] = loc[w].pack]
                                            ELSE manifest.idem]
              /\ applied' = applied \cup {<<w, loc[w].pack>>}
              /\ \/ Finish(w, "ok")
                 \/ Goto(w, "verify") /\ UNCHANGED result   \* reported as failed
         [] OTHER ->
              /\ Goto(w, "verify")
              /\ UNCHANGED <<manifest, applied, result>>
    /\ UNCHANGED <<bucket, ages, att, loc, expected, cond, gcVars>>

(* After a failed write, recognise our own write by its writer id.         *)
Verify(w) ==
    /\ pc[w] = "verify"
    /\ IF loc[w].pack \in manifest.writers
         THEN Finish(w, "ok")
         ELSE Goto(w, "load") /\ UNCHANGED result
    /\ UNCHANGED <<manifest, bucket, ages, att, loc, expected, cond, applied, gcVars>>

(* The request is cut off wherever it is: no answer reaches the caller.    *)
TimeOut(w) ==
    /\ GC
    /\ pc[w] \in Live
    /\ Finish(w, "error")
    /\ UNCHANGED <<manifest, bucket, ages, att, loc, expected, cond, applied, gcVars>>

-----------------------------------------------------------------------------
(* Time and the collector                                                  *)

(* A descriptor becomes older than the request deadline.                   *)
Expire(pk) ==
    /\ GC
    /\ pk \in stored \ expired
    /\ expired' = expired \cup {pk}
    /\ UNCHANGED <<manifest, bucket, chunkOld, reqVars, gcVars>>

(* The request uploading chunk c is still uploading that pack.             *)
Uploading(c) ==
    LET w == PackOf(c)[1] IN pc[w] = "chunk" /\ loc[w].pack = PackOf(c)

(* A chunk becomes older than the grace period: with RequestDeadline, only *)
(* once its request has stopped uploading it (no request outlives the      *)
(* grace period).                                                          *)
ChunkExpire(c) ==
    /\ GC
    /\ c \in chunks \ chunkOld
    /\ RequestDeadline => ~Uploading(c)
    /\ chunkOld' = chunkOld \cup {c}
    /\ UNCHANGED <<manifest, bucket, expired, reqVars, gcVars>>

OldPacks  == {pk \in stored : GCAgeCheck => pk \in expired}
OldOrphans == {c \in chunks : PackOf(c) \notin stored /\ (GCAgeCheck => c \in chunkOld)}

(* The collector's two reads: what is old (by listing objects) and the     *)
(* manifest, in the order ScanFirst gives.                                 *)
GCFirst ==
    /\ GC /\ gcPhase = "idle"
    /\ IF ScanFirst
         THEN /\ gcCand' = OldPacks /\ gcChunks' = OldOrphans
              /\ gcPhase' = "scanned" /\ UNCHANGED gcView
         ELSE /\ gcView' = manifest.packs /\ gcPhase' = "viewed"
              /\ UNCHANGED <<gcCand, gcChunks>>
    /\ UNCHANGED <<manifest, bucket, ages, reqVars>>

GCSecond ==
    /\ \/ /\ gcPhase = "scanned" /\ gcView' = manifest.packs
          /\ UNCHANGED <<gcCand, gcChunks>>
       \/ /\ gcPhase = "viewed" /\ gcCand' = OldPacks /\ gcChunks' = OldOrphans
          /\ UNCHANGED gcView
    /\ gcPhase' = "ready"
    /\ UNCHANGED <<manifest, bucket, ages, reqVars>>

(* Delete an old descriptor the manifest did not list, and its chunks.     *)
GCDelete(pk) ==
    /\ gcPhase = "ready"
    /\ pk \in (gcCand \ gcView) \cap stored
    /\ stored' = stored \ {pk}
    /\ chunks' = chunks \ ChunksOf(pk)
    /\ UNCHANGED <<manifest, ages, reqVars, gcVars>>

(* Delete an old chunk that no descriptor named.                           *)
GCDeleteChunk(c) ==
    /\ gcPhase = "ready"
    /\ c \in gcChunks \cap chunks
    /\ PackOf(c) \notin gcView
    /\ chunks' = chunks \ {c}
    /\ UNCHANGED <<manifest, stored, ages, reqVars, gcVars>>

GCEnd ==
    /\ gcPhase = "ready"
    /\ gcPhase' = "idle" /\ gcCand' = {} /\ gcChunks' = {} /\ gcView' = {}
    /\ UNCHANGED <<manifest, bucket, ages, reqVars>>

(* Every request has answered and no caller resends: the run is over.      *)
Terminated ==
    /\ \A w \in Writers : pc[w] \in {"idle", "done"}
    /\ UNCHANGED vars

Next ==
    \/ \E c \in Callers : CallerSend(c) \/ \E i \in 1..MaxTries : CallerResend(c, i)
    \/ \E r \in ApiReqs : ApiBegin(r) \/ ApiLoad(r)
    \/ \E p \in PushReqs : PushBegin(p) \/ PushLoad(p)
    \/ \E w \in Writers : Upload(w) \/ Chunk(w) \/ Write(w) \/ Verify(w) \/ TimeOut(w)
    \/ \E pk \in stored : Expire(pk) \/ GCDelete(pk)
    \/ \E c \in chunks : ChunkExpire(c) \/ GCDeleteChunk(c)
    \/ GCFirst \/ GCSecond \/ GCEnd
    \/ Terminated

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Properties                                                              *)

AppliedFor(c) == {a \in applied : Owner(a[1]) = c}

(* Everything the manifest names exists in the bucket: each listed pack's  *)
(* descriptor and every one of its chunks.                                 *)
ManifestResolvable ==
    /\ manifest.packs \subseteq stored
    /\ \A pk \in manifest.packs : ChunksOf(pk) \subseteq chunks
    /\ manifest.ref # None => manifest.ref \in stored

(* A caller's change is applied at most once, however many times it sends  *)
(* it and however its responses are lost.                                  *)
AtMostOnce ==
    \A c \in Callers : Cardinality(AppliedFor(c)) <= 1

(* A conflict is answered only for a change that was never applied, so a   *)
(* retry of a conditional write that succeeded never reports a conflict.   *)
ConflictMeansNothingWritten ==
    \A r \in ApiReqs : result[r] = "conflict" => AppliedFor(Owner(r)) = {}

(* A push is rejected only if it was never applied.                        *)
RejectMeansNothingWritten ==
    \A p \in PushReqs : result[p] = "rejected" => ~\E a \in applied : a[1] = p

(* Success is answered only for a change that was applied.                 *)
OkMeansWritten ==
    /\ \A r \in ApiReqs : result[r] = "ok" => AppliedFor(Owner(r)) # {}
    /\ \A p \in PushReqs : result[p] = "ok" => \E a \in applied : a[1] = p

(* A conditional write lands only on the head its caller read.             *)
ConditionalHonoured ==
    [][\A r \in ApiReqs :
         (cond[Owner(r)] /\ <<r, loc[r].pack>> \in applied' \ applied)
            => manifest.ref = expected[Owner(r)]]_vars

=============================================================================
