------------------------------- MODULE Review -------------------------------
(***************************************************************************)
(* Garbage collection of the nodes of one repository's review index. The   *)
(* rules are in docs/adr/0094-review-node-retention.md. Margit.tla models  *)
(* the commit protocol, so a commit here has only the steps that decide    *)
(* which nodes a manifest names and when.                                  *)
(***************************************************************************)
EXTENDS Integers, TLC

CONSTANTS
  Commits,    \* commits, each of which changes the index if there is one
  Enables,    \* the commits that turn review on. Without any, it starts on
  GCs,
  MaxRebase,  \* retries of a commit on a newer manifest
  MaxTime,    \* last tick of the store's clock

  \* Ticks. GC retains for R. A commit sends no CAS more than D after its first
  \* upload, and the store applies a CAS at most F after it was sent. A pod's
  \* clock is at most S ahead of or behind the store's. GC writes no observation
  \* while one is younger than E. A backup copies every object at most B after
  \* the manifest.
  R, D, F, S, E, B,

  Broken      \* the rule to break on purpose, or "none"

VARIABLES
  now,        \* the store's clock
  obj,        \* node -> LastModified, for each node in the bucket
  man,        \* the manifest: the commit that wrote it and the nodes of its tree
  net,        \* the manifest CASes that the store may still apply
  commit,
  obs,        \* the observations in the bucket
  rec,        \* GC run -> the observation it is about to write
  gc,         \* GC run -> its pass over the nodes
  named,      \* node -> when the last manifest that names it was replaced, for B
  viol        \* names of violated step properties

vars == <<now, obj, man, net, commit, obs, rec, gc, named, viol>>

\* A tree is a root and one leaf. A commit always replaces the root, and keeps
\* the leaf unless its records are in it. Every upload has a fresh key.
Node(x, try, part) == <<x, try, part>>

NoReview == {}
FirstTree == {Node("init", 0, "root"), Node("init", 0, "leaf")}

\* The first nodes are old enough to delete as soon as they are unreferenced.
FirstUpload == 0 - 2 * R - 1

NoObs == [at |-> 0, time |-> 0, tree |-> {}]
C0 == [pc |-> "idle", snap |-> [by |-> <<"init", 0>>, tree |-> {}], start |-> -1, rebases |-> 0,
       tree |-> {}]
G0 == [pc |-> "idle", seen |-> NoObs, tree |-> {}, limit |-> 0, del |-> {}]

Init ==
  /\ now = 0
  /\ man = [by |-> <<"init", 0>>, tree |-> IF Enables = {} THEN FirstTree ELSE NoReview]
  /\ obj = [k \in man.tree |-> FirstUpload]
  /\ net = {} /\ obs = {} /\ viol = {}
  /\ commit = [x \in Commits |-> C0]
  /\ rec = [x \in GCs |-> NoObs]
  /\ gc = [x \in GCs |-> G0]
  /\ named = [k \in {} |-> 0]

-----------------------------------------------------------------------------
\* A commit, Spec 5. A writer that dies takes no more steps, and its CAS stays in
\* net. A resend is a later send, which CommitSend already allows.

\* Reads the manifest. An enable refuses a repository that has review.
CommitRead(x) ==
  /\ \/ commit[x].pc = "idle"
     \/ /\ commit[x].pc = "wait" /\ man # commit[x].snap
        /\ commit[x].rebases < MaxRebase
  /\ x \in Enables => man.tree = NoReview
  /\ commit' = [commit EXCEPT ![x].pc = "upload", ![x].snap = man,
                              ![x].rebases = IF commit[x].pc = "wait" THEN @ + 1 ELSE @]
  /\ UNCHANGED <<now, obj, man, net, obs, rec, gc, named, viol>>

\* Uploads the new nodes. A push to a repository without review has none.
CommitUpload(x) ==
  /\ commit[x].pc = "upload"
  /\ LET c == commit[x]
         root == Node(x, c.rebases, "root")
         leaf == Node(x, c.rebases, "leaf")
         kept == {k \in c.snap.tree : k[3] = "leaf"}
     IN \E new \in IF x \in Enables THEN {{root, leaf}}
                   ELSE IF c.snap.tree = NoReview THEN {{}}
                   ELSE {{root}, {root, leaf}} :
          /\ obj' = [k \in DOMAIN obj \cup new |-> IF k \in new THEN now ELSE obj[k]]
          /\ commit' = [commit EXCEPT ![x].pc = "send",
                          ![x].tree = IF leaf \in new \/ new = {} THEN new ELSE new \cup kept,
                          ![x].start = IF @ = -1 THEN now ELSE @]
  /\ UNCHANGED <<now, man, net, obs, rec, gc, named, viol>>

\* No manifest comes back, so a CAS on a replaced one can never apply.
CommitSend(x) ==
  /\ commit[x].pc = "send"
  /\ now - commit[x].start <= D \/ Broken = "noCommitBound"
  /\ net' = IF man # commit[x].snap THEN net
            ELSE net \cup {[from |-> x, at |-> now,
                            next |-> [by |-> <<x, commit[x].rebases>>, tree |-> commit[x].tree]]}
  /\ commit' = [commit EXCEPT ![x].pc = "wait"]
  /\ UNCHANGED <<now, obj, man, obs, rec, gc, named, viol>>

\* Every CAS in net expects the current manifest, so the others fail.
Apply(r) ==
  /\ man' = r.next
  /\ net' = {}
  /\ named' = [k \in DOMAIN named \cup (man.tree \ r.next.tree) |->
                 IF k \in man.tree THEN now ELSE named[k]]
  /\ commit' = [commit EXCEPT ![r.from] = [C0 EXCEPT !.pc = "done"]]
  /\ UNCHANGED <<now, obj, obs, rec, gc, viol>>

-----------------------------------------------------------------------------
\* Garbage collection. A run first writes an observation if that is due, and then
\* deletes nodes. The model allows more than the rules do, which needs fewer states:
\*
\* - The two parts of a run overlap.
\* - A pass uses any observation from before the cutoff, not only the newest.
\* - A pass can leave out any node and end at any point.
\* - Every time is as late as a pod's clock can show it. With an earlier one, GC
\*   deletes only some of the same nodes, and a pass can leave the others out.

Latest == now + S

\* Reads the manifest and lists the observations. The time is from before that.
Observe(x) ==
  /\ rec[x] = NoObs /\ man.tree # NoReview
  /\ \A o \in obs : o.time <= Latest - E
  /\ rec' = [rec EXCEPT ![x] = [at |-> IF Broken = "observationClock" THEN now - S ELSE Latest,
                               time |-> 0, tree |-> man.tree]]
  /\ UNCHANGED <<now, obj, man, net, commit, obs, gc, named, viol>>

\* Writes the observation, or fails or dies before that.
ObservePut(x) ==
  /\ rec[x] # NoObs
  /\ rec' = [rec EXCEPT ![x] = NoObs]
  /\ LET at == IF Broken = "lateObservation" THEN Latest ELSE rec[x].at
     IN obs' \in {obs, obs \cup {[rec[x] EXCEPT !.at = at, !.time = now]}}
  /\ UNCHANGED <<now, obj, man, net, commit, gc, named, viol>>

SetGC(x, record) == gc' = [gc EXCEPT ![x] = record]

\* Judged by LastModified, not by the pod's clock that the observation names.
OldObs ==
  {o \in obs : \/ (IF Broken = "observationClock" THEN o.at ELSE o.time) < Latest - R
               \/ Broken = "youngObservation"}

\* Fixes the cutoff, picks the observation and reads the manifest. A repository
\* without review needs no observation, because its nodes are those of an abandoned
\* enable.
GCRead(x) ==
  /\ gc[x].pc = "idle"
  /\ IF man.tree = NoReview \/ Broken = "uploadAge"
     THEN SetGC(x, [G0 EXCEPT !.pc = "list", !.tree = man.tree, !.limit = Latest - R])
     ELSE \E o \in OldObs :
            SetGC(x, [G0 EXCEPT !.pc = "list", !.tree = man.tree, !.seen = o,
                        !.limit = IF Broken = "nodeCutoff" THEN Latest - R ELSE o.at - R])
  /\ UNCHANGED <<now, obj, man, net, commit, obs, rec, named, viol>>

\* A node of an enable that failed for good: no manifest has ever named it, and no
\* CAS that names it is under way or still to come.
Abandoned(k) ==
  /\ k[1] \in Enables /\ man.tree = NoReview /\ net = {}
  /\ commit[k[1]].pc \in {"wait", "done"}

\* Lists the candidates and walks both trees. A missing node ends the pass.
GCList(x) ==
  /\ gc[x].pc = "list"
  /\ LET g == gc[x]
         trees == (IF Broken = "noCurrentTree" THEN {} ELSE g.tree) \cup
                  (IF Broken = "noObservedTree" THEN {} ELSE g.seen.tree)
         limit == IF Broken = "lateClock" /\ g.tree = NoReview THEN Latest - R ELSE g.limit
     IN IF ~(trees \subseteq DOMAIN obj) THEN SetGC(x, G0)
        ELSE SetGC(x, [G0 EXCEPT !.pc = "delete", !.seen = g.seen,
                         !.del = {k \in DOMAIN obj \ trees :
                                    \/ obj[k] < limit \/ Broken = "noAge"
                                    \/ Broken = "abandonedAge" /\ Abandoned(k) /\ obj[k] = limit}])
  /\ UNCHANGED <<now, obj, man, net, commit, obs, rec, named, viol>>

\* A backup that copied the manifest just before it was replaced still needs its
\* nodes for B. A pod's clock that is S ahead shortens the retention by S. Another
\* run may have deleted the node already, and then this DELETE does nothing.
GCDelete(x) ==
  /\ gc[x].pc = "delete"
  /\ \E k \in gc[x].del :
       /\ obj' = [q \in DOMAIN obj \ {k} |-> obj[q]]
       /\ SetGC(x, [gc[x] EXCEPT !.del = @ \ {k}])
       /\ viol' = viol \cup (IF k \in DOMAIN named THEN {"backup"} ELSE {})
                       \cup (IF k \in DOMAIN obj /\ now - obj[k] <= R - S
                             THEN {"young"} ELSE {})
  /\ UNCHANGED <<now, man, net, commit, obs, rec, named>>

\* Deletes the observation and all older ones, in any order, after the last node.
GCForget(x) ==
  /\ gc[x].pc = "delete" /\ gc[x].del = {}
  /\ \E o \in obs :
       /\ gc[x].seen # NoObs /\ o.at <= gc[x].seen.at
       /\ obs' = obs \ {o}
  /\ UNCHANGED <<now, obj, man, net, commit, rec, gc, named, viol>>

\* The pass ends, at any point, because it is done, failed or died. The next batch
\* is a new pass here, because it reads the manifest and lists the nodes again.
GCEnd(x) ==
  /\ gc[x].pc # "idle"
  /\ SetGC(x, G0)
  /\ UNCHANGED <<now, obj, man, net, commit, obs, rec, named, viol>>

-----------------------------------------------------------------------------

\* Drops what no longer matters: a CAS after F, in named a node after B, and a
\* commit that can't send or retry any more.
Tick ==
  /\ now < MaxTime
  /\ now' = now + 1
  /\ net' = {r \in net : now' - r.at <= F}
  /\ named' = [k \in {q \in DOMAIN named : now' - named[q] <= B} |-> named[k]]
  /\ commit' = [x \in Commits |->
       IF \/ /\ commit[x].start # -1 /\ now' - commit[x].start > D /\ Broken # "noCommitBound"
             /\ \A r \in net' : r.from # x
          \/ /\ commit[x].pc = "wait" /\ commit[x].rebases = MaxRebase
             /\ \A r \in net' : r.from # x
       THEN [C0 EXCEPT !.pc = "done"] ELSE commit[x]]
  /\ UNCHANGED <<obj, man, obs, rec, gc, viol>>

\* A bucket writer stores an older tree in a new observation. Its MAC is wrong, so GC
\* uses the record only if it skips that check.
Forge ==
  /\ Broken = "noMac"
  /\ man.tree # FirstTree /\ obs = {}
  /\ obs' = {[at |-> Latest, time |-> now, tree |-> FirstTree]}
  /\ UNCHANGED <<now, obj, man, net, commit, rec, gc, named, viol>>

Next ==
  \/ \E x \in Commits : CommitRead(x) \/ CommitUpload(x) \/ CommitSend(x)
  \/ \E r \in net : Apply(r)
  \/ \E x \in GCs : \/ Observe(x) \/ ObservePut(x) \/ GCRead(x) \/ GCList(x)
                    \/ GCDelete(x) \/ GCForget(x) \/ GCEnd(x)
  \/ Tick
  \/ Forge

Spec == Init /\ [][Next]_vars

\* GC runs are interchangeable, so TLC visits only one order of them.
AnyGC == Permutations(GCs)

-----------------------------------------------------------------------------

\* Every node that the manifest names exists.
LiveExists == man.tree \subseteq DOMAIN obj

\* A backup that takes at most B finds every node its manifest names.
BackupKept == "backup" \notin viol

\* GC retains every node after its upload, also one that no manifest ever named.
UploadKept == "young" \notin viol

\* Not properties of the protocol. broken.txt expects both to fail, which shows that
\* GC deletes a replaced node and a node of an abandoned enable. Only GCDelete removes
\* a node from obj. The first tree is there from the start if review is on, and an
\* enable uploads its root and leaf together.
KeepsReplaced == FirstTree \subseteq DOMAIN obj
KeepsAbandoned ==
  \A k \in DOMAIN obj : Abandoned(k) =>
    {Node(k[1], k[2], "root"), Node(k[1], k[2], "leaf")} \subseteq DOMAIN obj
=============================================================================
