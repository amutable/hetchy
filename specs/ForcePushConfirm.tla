-------------------------- MODULE ForcePushConfirm --------------------------
(***************************************************************************)
(* Confirming a force push by repeating it.                                *)
(*                                                                         *)
(* One branch, a few commits with a fixed ancestry, and pushers who read   *)
(* the branch and push it from the value they read (old) to a commit of    *)
(* their choice (new). A fast-forward is applied as today. A               *)
(* non-fast-forward update is refused the first time, and the refusal is   *)
(* recorded in the manifest as a pending confirmation <<pusher, old, new>>; *)
(* the same pusher pushing the same update again, while the confirmation   *)
(* is pending, has it applied. Confirmations expire (Expire: the window    *)
(* passes) and are consumed when used.                                     *)
(*                                                                         *)
(* Every decision is made inside the manifest's compare-and-swap, as       *)
(* manifest.Update does: the write lands only on the version read, else    *)
(* the pusher reads again and decides afresh. A refusal also writes (it    *)
(* records the confirmation).                                              *)
(*                                                                         *)
(* Safe: a non-fast-forward update is applied only if that pusher's        *)
(* refusal of exactly that update is still live (issued, not expired, not  *)
(* yet used). The hazards (specs/hazards/) show the designs it rejects:    *)
(* confirmations not tied to the pusher, not consumed when used, or        *)
(* checked on arrival rather than inside the update.                       *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Pushers,           \* who pushes
    MaxPushes,         \* pushes each pusher may send (bounds the model)
    PerPusher,         \* a confirmation is the pusher's own
    ConsumeOnUse,      \* a used confirmation is removed
    CheckInUpdate      \* the confirmation is checked inside the update

ASSUME {PerPusher, ConsumeOnUse, CheckInUpdate} \subseteq BOOLEAN

(* Three commits: 1 is the parent of 2; 3 is unrelated to both. The       *)
(* branch starts at 2, so 2 -> 3, 2 -> 1 and 3 -> 2 rewrite history and    *)
(* 1 -> 2 fast-forwards.                                                   *)
Commits == {1, 2, 3}
Anc == {<<x, x>> : x \in Commits} \cup {<<1, 2>>}   \* <<x, y>>: x is y or an ancestor of y
Start == 2

FF(old, new) == <<old, new>> \in Anc

\* What a confirmation records: the pusher, unless confirmations are shared.
Key(p, old, new) == IF PerPusher THEN <<p, old, new>> ELSE <<"anyone", old, new>>

VARIABLES
    ref,      \* the branch
    ver,      \* the manifest's version
    pending,  \* confirmations in the manifest
    pc,       \* each pusher's step
    req,      \* each pusher's push: old, new, version read, pending read
    sent,     \* pushes each pusher has sent
    live,     \* ghost: <<p, old, new>> refused, not expired, not used
    bad       \* ghost: a non-fast-forward update applied without a live refusal

vars == <<ref, ver, pending, pc, req, sent, live, bad>>

Updates == Commits \X Commits
Steps == {"idle", "read", "write", "confirm", "done"}

TypeOK ==
    /\ ref \in Commits
    /\ ver \in Nat
    /\ pc \in [Pushers -> Steps]
    /\ sent \in [Pushers -> 0..MaxPushes]
    /\ bad \in BOOLEAN

Init ==
    /\ ref = Start
    /\ ver = 0
    /\ pending = {}
    /\ pc = [p \in Pushers |-> "idle"]
    /\ req = [p \in Pushers |-> [old |-> Start, new |-> Start, ver |-> 0, pending |-> {}]]
    /\ sent = [p \in Pushers |-> 0]
    /\ live = {}
    /\ bad = FALSE

(* A pusher reads the branch and chooses a new value for it: its first    *)
(* push, or another after the last ended.                                  *)
Choose(p) ==
    /\ pc[p] \in {"idle", "done"}
    /\ sent[p] < MaxPushes
    /\ \E new \in Commits \ {ref}:
         req' = [req EXCEPT ![p] = [old |-> ref, new |-> new, ver |-> ver, pending |-> pending]]
    /\ sent' = [sent EXCEPT ![p] = @ + 1]
    /\ pc' = [pc EXCEPT ![p] = "write"]
    /\ UNCHANGED <<ref, ver, pending, live, bad>>

(* Told to confirm, it sends the same push again (or gives up: Stop).      *)
Repeat(p) ==
    /\ pc[p] = "confirm"
    /\ sent[p] < MaxPushes
    /\ sent' = [sent EXCEPT ![p] = @ + 1]
    /\ pc' = [pc EXCEPT ![p] = "read"]
    /\ UNCHANGED <<ref, ver, pending, req, live, bad>>

Stop(p) ==
    /\ pc[p] = "confirm"
    /\ pc' = [pc EXCEPT ![p] = "done"]
    /\ UNCHANGED <<ref, ver, pending, req, sent, live, bad>>

(* The server reads the manifest for the push (again, after losing a race). *)
Read(p) ==
    /\ pc[p] = "read"
    /\ req' = [req EXCEPT ![p].ver = ver, ![p].pending = pending]
    /\ pc' = [pc EXCEPT ![p] = "write"]
    /\ UNCHANGED <<ref, ver, pending, sent, live, bad>>

(* The conditional write: decide, against the version read.                *)
Write(p) ==
    LET r == req[p]
        k == Key(p, r.old, r.new)
        confirmed == k \in (IF CheckInUpdate THEN pending ELSE r.pending)
    IN
    /\ pc[p] = "write"
    /\ IF ver # r.ver
         THEN \* lost the race: read again
              /\ pc' = [pc EXCEPT ![p] = "read"]
              /\ UNCHANGED <<ref, ver, pending, live, bad>>
         ELSE /\ ver' = ver + 1
              /\ CASE ref # r.old ->
                        \* stale: the branch moved since it was read
                        /\ pc' = [pc EXCEPT ![p] = "done"]
                        /\ UNCHANGED <<ref, pending, live, bad>>
                   [] FF(r.old, r.new) ->
                        /\ ref' = r.new
                        /\ pc' = [pc EXCEPT ![p] = "done"]
                        /\ UNCHANGED <<pending, live, bad>>
                   [] confirmed ->
                        /\ ref' = r.new
                        /\ bad' = (bad \/ <<p, r.old, r.new>> \notin live)
                        /\ live' = live \ {<<p, r.old, r.new>>}
                        /\ pending' = IF ConsumeOnUse THEN pending \ {k} ELSE pending
                        /\ pc' = [pc EXCEPT ![p] = "done"]
                   [] OTHER ->
                        \* refused, with a confirmation to repeat it
                        /\ pending' = pending \cup {k}
                        /\ live' = live \cup {<<p, r.old, r.new>>}
                        /\ pc' = [pc EXCEPT ![p] = "confirm"]
                        /\ UNCHANGED <<ref, bad>>
    /\ UNCHANGED <<req, sent>>

(* A confirmation's window passes (its record expires in the manifest).    *)
Expire(k) ==
    /\ k \in pending
    /\ pending' = pending \ {k}
    /\ live' = {x \in live : Key(x[1], x[2], x[3]) # k}
    /\ UNCHANGED <<ref, ver, pc, req, sent, bad>>

Next ==
    \/ \E p \in Pushers: Choose(p) \/ Repeat(p) \/ Stop(p) \/ Read(p) \/ Write(p)
    \/ \E k \in pending: Expire(k)

Spec == Init /\ [][Next]_vars

(* A non-fast-forward update is applied only on a live refusal of exactly *)
(* that update, to that pusher.                                            *)
Safe == ~bad

=============================================================================
