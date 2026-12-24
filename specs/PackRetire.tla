----------------------------- MODULE PackRetire -----------------------------
(***************************************************************************)
(* Pack consolidation: packs leaving the list.                             *)
(*                                                                         *)
(* Until consolidation, a listed pack never became unlisted, so garbage   *)
(* collection could delete any unlisted pack older than the grace period  *)
(* (ManifestUpdate.tla). Consolidation unlists packs that are old, while   *)
(* requests that opened a snapshot listing them may still be reading them *)
(* until their deadline. So consolidation records, in the same            *)
(* compare-and-swap that unlists them, when each pack was retired, and    *)
(* the collector spares a retired pack until its retirement is older than *)
(* the grace period, which must be at least a request's longest life.     *)
(*                                                                         *)
(* Pushes add a pack and list it. Readers open a snapshot (the list as it *)
(* is) and may read its packs until their deadline. Consolidation reads   *)
(* the list, writes one pack holding all their objects, and later, if     *)
(* those packs are all still listed and before its update deadline,       *)
(* replaces them by it, keeping whatever was pushed meanwhile. The        *)
(* collector lists the store first, then reads the manifest, and deletes  *)
(* what is unlisted, old, and not recently retired. Retirement records    *)
(* are dropped once older than the grace period.                          *)
(*                                                                         *)
(* Safe: no reader within its deadline lacks a pack of its snapshot; no   *)
(* listed pack is missing; no pushed object is lost. The hazards          *)
(* (specs/hazards/PackRetire.*.cfg): retiring without a record, a grace   *)
(* period shorter than a request, records dropped early.                  *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    MaxPushes,      \* pushes (each a pack holding one new object)
    MaxReaders,     \* snapshots opened
    MaxTime,        \* the clock's bound
    MaxRequest,     \* how long a reader may read after opening
    MaxUpdate,      \* how long after writing its pack consolidation may list it
    Grace,          \* the collector's grace period
    PruneAge,       \* retirement records older than this are dropped
    RecordRetired,  \* consolidation records when it retired each pack
    MinMerged       \* the fewest packs replaced by one: 2, or 1 to rebuild

ASSUME RecordRetired \in BOOLEAN /\ MinMerged \in 1..2

Packs == 1..(MaxPushes + 2)      \* pushes' packs, and consolidations'

VARIABLES
    now,       \* the clock
    store,     \* the packs in the store: pack -> time written
    contents,  \* pack -> the objects it holds
    listed,    \* the manifest's list
    retired,   \* the manifest's retirement records: set of <<pack, time>>
    pushed,    \* pushes made (also the next object's name)
    made,      \* packs made (the next pack's name)
    readers,   \* snapshots opened: set of [snap, opened]
    cons,      \* a consolidation under way: [from, pack] or none
    gc,        \* the collector's run: [active, candidates listed from the store]
    visible    \* ghost: objects pushes made visible

vars == <<now, store, contents, listed, retired, pushed, made, readers, cons, gc, visible>>

None == [none |-> TRUE]

Init ==
    /\ now = 0
    /\ store = [p \in {} |-> 0]
    /\ contents = [p \in {} |-> {}]
    /\ listed = {}
    /\ retired = {}
    /\ pushed = 0
    /\ made = 0
    /\ readers = {}
    /\ cons = None
    /\ gc = [active |-> FALSE, cands |-> {}]
    /\ visible = {}

\* Add a pack, written at now, to the store.
AddPack(p, objs) ==
    /\ store' = [q \in DOMAIN store \cup {p} |-> IF q = p THEN now ELSE store[q]]
    /\ contents' = [q \in DOMAIN contents \cup {p} |-> IF q = p THEN objs ELSE contents[q]]

(* A push writes a pack and lists it (the upload's own race with the      *)
(* collector is ManifestUpdate.tla's).                                     *)
Push ==
    /\ pushed < MaxPushes /\ made < Cardinality(Packs)
    /\ AddPack(made + 1, {pushed + 1})
    /\ listed' = listed \cup {made + 1}
    /\ visible' = visible \cup {pushed + 1}
    /\ pushed' = pushed + 1
    /\ made' = made + 1
    /\ UNCHANGED <<now, retired, readers, cons, gc>>

Open ==
    /\ Cardinality(readers) < MaxReaders
    /\ readers' = readers \cup {[snap |-> listed, opened |-> now]}
    /\ UNCHANGED <<now, store, contents, listed, retired, pushed, made, cons, gc, visible>>

(* Consolidation: read the list, write one pack of what some of its packs *)
(* hold (the implementation merges two or more, keeping a pack four times *)
(* the size of the rest as it is); or rebuilding, which writes one pack   *)
(* again to replace it.                                                    *)
ConsolidateWrite ==
    /\ cons = None
    /\ made < Cardinality(Packs)
    /\ \E from \in SUBSET listed :
        /\ Cardinality(from) >= MinMerged
        /\ AddPack(made + 1, UNION {contents[p] : p \in from})
        /\ cons' = [from |-> from, pack |-> made + 1, written |-> now]
    /\ made' = made + 1
    /\ UNCHANGED <<now, listed, retired, pushed, readers, gc, visible>>

(* Then, in one compare-and-swap: if the packs it read are all still      *)
(* listed and the update deadline has not passed, replace them by its     *)
(* pack, keeping the rest, and record each as retired now; else give up   *)
(* (its pack, unlisted, is garbage).                                       *)
ConsolidateList ==
    /\ cons # None
    /\ IF cons.from \subseteq listed /\ now - cons.written <= MaxUpdate
         THEN /\ listed' = (listed \ cons.from) \cup {cons.pack}
              /\ retired' = IF RecordRetired
                              THEN retired \cup {<<p, now>> : p \in cons.from}
                              ELSE retired
         ELSE UNCHANGED <<listed, retired>>
    /\ cons' = None
    /\ UNCHANGED <<now, store, contents, pushed, made, readers, gc, visible>>

RecentlyRetired(p) == \E r \in retired : r[1] = p /\ now - r[2] <= Grace

(* The collector, first: the packs in the store older than the grace      *)
(* period.                                                                 *)
GCList ==
    /\ ~gc.active
    /\ gc' = [active |-> TRUE, cands |-> {p \in DOMAIN store : now - store[p] > Grace}]
    /\ UNCHANGED <<now, store, contents, listed, retired, pushed, made, readers, cons, visible>>

(* Then it reads the manifest and deletes the candidates neither listed   *)
(* nor recently retired.                                                   *)
GCDelete ==
    /\ gc.active
    /\ LET doomed == {p \in gc.cands : p \notin listed /\ ~RecentlyRetired(p)}
       IN /\ store' = [q \in DOMAIN store \ doomed |-> store[q]]
          /\ contents' = [q \in DOMAIN contents \ doomed |-> contents[q]]
    /\ gc' = [active |-> FALSE, cands |-> {}]
    /\ UNCHANGED <<now, listed, retired, pushed, made, readers, cons, visible>>

(* Any manifest write drops retirement records older than PruneAge.       *)
Prune ==
    /\ \E r \in retired : now - r[2] > PruneAge
    /\ retired' = {r \in retired : now - r[2] <= PruneAge}
    /\ UNCHANGED <<now, store, contents, listed, pushed, made, readers, cons, gc, visible>>

Tick ==
    /\ now < MaxTime
    /\ now' = now + 1
    /\ UNCHANGED <<store, contents, listed, retired, pushed, made, readers, cons, gc, visible>>

Next == Push \/ Open \/ ConsolidateWrite \/ ConsolidateList \/ GCList \/ GCDelete \/ Prune \/ Tick

Spec == Init /\ [][Next]_vars

TypeOK ==
    /\ now \in 0..MaxTime
    /\ listed \subseteq Packs
    /\ pushed \in 0..MaxPushes

\* No reader within its deadline lacks a pack of its snapshot.
SafeReads ==
    \A r \in readers : now <= r.opened + MaxRequest => r.snap \subseteq DOMAIN store

\* Every listed pack is in the store.
ListedPresent == listed \subseteq DOMAIN store

\* Every object a push made visible is in a listed pack.
NoLostObjects == visible \subseteq UNION {contents[p] : p \in listed}

=============================================================================
