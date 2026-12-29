------------------------------- MODULE Margit -------------------------------
(***************************************************************************)
(* The commit protocol, compaction, garbage collection and cache reads of  *)
(* one repository. docs/adr/0056-formal-model.md says what is modeled, and *)
(* model/README.md says how to run it. The rules are in docs/spec/05-wal.md*)
(* and docs/spec/03-bucket-layout.md, section 7.                           *)
(***************************************************************************)
EXTENDS Integers, Sequences, FiniteSets

CONSTANTS
  Pods, Pushes, Compactions, GCs, Readers,
  MaxResend,   \* resends of one manifest CAS, and merges of a compaction
  MaxRebase,   \* retries of a push on a newer manifest
  MaxRestart,  \* pod restarts
  MaxForge,    \* manifests the bucket writer writes
  MaxTime,     \* last tick of the store's clock

  \* Ticks. A pack is retained for R. A writer sends no CAS more than D after
  \* its first upload, and the store applies a CAS at most F after it was sent.
  \* A compaction sends its CAS at most C after its checkpoint upload. GC's
  \* clock is at most S ahead of or behind the store's.
  R, D, F, C, S,

  SameRef,     \* TRUE if every push moves the same ref
  Broken       \* the rule to break on purpose, or "none"

VARIABLES
  now,         \* the store's clock
  obj,         \* key -> LastModified, for each immutable object in the bucket
  man,         \* the manifest
  net,         \* every manifest CAS ever sent. The store may apply one late
  push, comp, gc, reader,
  hw,          \* pod -> high-water seq
  top,         \* pod -> highest seq it accepted or committed, kept apart from hw
  acc,         \* pod -> last accepted manifest
  cache,       \* pod -> manifest the cached files match
  restarts, forges,
  viol,        \* names of violated step properties
  hist,        \* every manifest so far, for the bucket writer to restore
  named        \* key -> last time a manifest named an object it no longer names

vars == <<now, obj, man, net, push, comp, gc, reader, hw, top, acc, cache,
          restarts, forges, viol, hist, named>>

Max(a, b) == IF a > b THEN a ELSE b
Range(q) == {q[i] : i \in 1..Len(q)}

-----------------------------------------------------------------------------
\* Objects. An immutable object's key carries its content, so reading the
\* object means checking that its key is in obj.

None  == <<"none">>
NoMan == [seq |-> -1]

Refs == IF SameRef THEN {"main"} ELSE Pushes
Ref(x) == IF SameRef THEN "main" ELSE x

\* st is the state the entry signs, a map from each ref to the push that set it.
\* It stands for all the state an entry signs, including that there is no review
\* state. No operation enables review yet, so st has no separate value for it.
EntryKey(seq, x, attempt, st) == <<"entry", seq, x, attempt, st>>
PackKey(x) == <<"pack", x>>
CheckpointKey(x, folded, replaced, previous) ==
  <<"checkpoint", x, folded, replaced, previous>>

RECURSIVE Chain(_)
Chain(ck) == IF ck = None THEN {} ELSE {ck} \cup Chain(ck[5])

Listed(m) == Range(m.entries) \cup UNION {Range(ck[3]) : ck \in Chain(m.ck)}
Live(m) == m.packs \cup Listed(m) \cup Chain(m.ck)

\* The manifest stands for its own version, as an S3 ETag does.
Token(t) == IF Broken = "noToken" THEN <<>> ELSE t

\* Without a push there is nothing to repack, so the log starts with two packs.
InitPacks == IF Pushes = {} THEN {PackKey("init"), PackKey("init2")} ELSE {PackKey("init")}
InitState == [x \in Refs |-> "init"]
InitEntry == EntryKey(1, "init", 0, InitState)
M0 == [seq |-> 1, st |-> InitState, packs |-> InitPacks, entries |-> <<InitEntry>>,
       ck |-> None, tok |-> Token(<<"init", 0>>)]

SomePod == CHOOSE p \in Pods : TRUE
P0 == [pc |-> "idle", pod |-> SomePod, old |-> "init", snap |-> M0, start |-> 0,
       next |-> M0, entry |-> None, note |-> 0, floor |-> 0, m |-> M0, resends |-> 0,
       rebases |-> 0, landed |-> FALSE, res |-> "none"]
C0 == [pc |-> "idle", snap |-> M0, start |-> 0, ckTime |-> 0, folded |-> <<>>,
       replaced |-> {}, previous |-> None, ck |-> None, next |-> M0, tries |-> 0]
G0 == [pc |-> "idle", cutoff |-> 0, live |-> {}, chain |-> {}, del |-> {}]
R0 == [pc |-> "idle", pod |-> SomePod, note |-> 0, floor |-> 0, at |-> 0, m |-> M0]

Init ==
  /\ now = 0 /\ man = M0 /\ net = {} /\ hist = {M0}
  /\ obj = [k \in InitPacks \cup {InitEntry} |-> 0]
  /\ push \in [Pushes -> {[P0 EXCEPT !.pod = p] : p \in Pods}]
  /\ comp = [x \in Compactions |-> C0]
  /\ gc = [x \in GCs |-> G0]
  /\ reader \in [Readers -> {[R0 EXCEPT !.pod = p] : p \in Pods}]
  /\ hw = [p \in Pods |-> 0]
  /\ top = [p \in Pods |-> 0]
  /\ acc = [p \in Pods |-> NoMan]
  /\ cache = [p \in Pods |-> NoMan]
  /\ restarts = 0 /\ forges = 0 /\ viol = {}
  /\ named = [k \in {} |-> 0]

\* Uploads k create-only. Every key is fresh.
Put(k) == obj' = [q \in DOMAIN obj \cup {k} |-> IF q = k THEN now ELSE obj[q]]

\* Replaces the manifest. hist and named are kept only where a property needs
\* them, because they multiply the states.
SetManifest(m) ==
  /\ man' = m
  /\ hist' = IF MaxForge > 0 THEN hist \cup {m} ELSE hist
  /\ named' = IF MaxTime = 0 THEN named
              ELSE [k \in (DOMAIN named \cup Live(man)) \ Live(m) |->
                      IF k \in Live(man) THEN now ELSE named[k]]

-----------------------------------------------------------------------------
\* The guard, Spec 5 section 2.1. A read notes the high-water seq and gets the
\* manifest in one step, and checks and accepts it in a later one. In Passes,
\* e[5] = m.st stands for both comparisons with the head entry, the state hash
\* and the absence of a review hash.

RECURSIVE FindHead(_, _, _)
FindHead(seq, entries, ck) ==
  LET hits == {e \in Range(entries) : e[2] = seq} IN
  IF hits # {} THEN CHOOSE e \in hits : TRUE
  ELSE IF ck \notin DOMAIN obj THEN None
  ELSE FindHead(seq, ck[3], ck[5])
HeadEntry(m) == FindHead(m.seq, m.entries, m.ck)

Passes(p, note, m) ==
  /\ m.seq >= note \/ Broken = "noHighWater"
  /\ \/ m = acc[p]
     \/ Broken = "noStateCheck"
     \/ LET e == HeadEntry(m) IN
        IF e = None THEN Broken = "noHeadPasses" ELSE e \in DOMAIN obj /\ e[5] = m.st

Accept(p, m) ==
  /\ hw' = [hw EXCEPT ![p] = IF Broken = "lowerHighWater" THEN m.seq ELSE Max(@, m.seq)]
  /\ top' = [top EXCEPT ![p] = Max(@, m.seq)]
  /\ acc' = IF m.seq >= hw[p] THEN [acc EXCEPT ![p] = m] ELSE acc

\* What an accepted manifest violates, judged without the guard's own checks.
\* floor is the pod's top from the step that got the manifest.
Faults(floor, m) ==
  (IF m.seq < floor THEN {"rollback"} ELSE {}) \cup
  (IF \E k \in DOMAIN obj : k[1] = "entry" /\ k[2] = m.seq /\ k[5] = m.st
   THEN {} ELSE {"forged"})

-----------------------------------------------------------------------------
\* A push, Spec 5 sections 3 to 6.

SetPush(x, rec) == push' = [push EXCEPT ![x] = rec]

\* The client reads the ref it is going to move.
PushFetch(x) ==
  /\ push[x].pc = "idle"
  /\ SetPush(x, [push[x] EXCEPT !.pc = "fetched", !.old = man.st[Ref(x)]])
  /\ UNCHANGED <<now, obj, man, net, comp, gc, reader, hw, top, acc, cache, restarts, forges, viol, hist, named>>

\* Reads the manifest, for the snapshot or for a read-back.
PushGet(x) ==
  /\ push[x].pc \in {"fetched", "back"}
  /\ SetPush(x, [push[x] EXCEPT !.pc = IF @ = "fetched" THEN "snap" ELSE "judge",
                                !.note = hw[push[x].pod], !.floor = top[push[x].pod], !.m = man])
  /\ UNCHANGED <<now, obj, man, net, comp, gc, reader, hw, top, acc, cache, restarts, forges, viol, hist, named>>

PushSnapshot(x) ==
  /\ push[x].pc = "snap"
  /\ LET p == push[x].pod
         m == push[x].m
         u == [push[x] EXCEPT !.m = M0, !.note = 0, !.floor = 0]
     IN IF Passes(p, push[x].note, m)
        THEN /\ Accept(p, m)
             /\ viol' = viol \cup Faults(push[x].floor, m)
             /\ IF m.st[Ref(x)] = u.old \/ Broken = "noStaleCheck"
                THEN SetPush(x, [u EXCEPT !.pc = "pack", !.snap = m])
                ELSE SetPush(x, [u EXCEPT !.pc = "done", !.res = "stale"])
        ELSE /\ SetPush(x, [u EXCEPT !.pc = "done", !.res = "failed"])
             /\ UNCHANGED <<hw, top, acc, viol>>
  /\ UNCHANGED <<now, obj, man, net, comp, gc, reader, cache, restarts, forges, hist, named>>

PushPack(x) ==
  /\ push[x].pc = "pack"
  /\ Put(PackKey(x))
  /\ SetPush(x, [push[x] EXCEPT !.pc = "entry", !.start = now])
  /\ UNCHANGED <<now, man, net, comp, gc, reader, hw, top, acc, cache, restarts, forges, viol, hist, named>>

\* Signs and uploads the entry, and builds the next manifest.
PushEntry(x) ==
  /\ push[x].pc = "entry"
  /\ LET s == push[x].snap
         st == [s.st EXCEPT ![Ref(x)] = x]
         e == EntryKey(s.seq + 1, x, push[x].rebases, st)
         m == [s EXCEPT !.seq = @ + 1, !.st = st, !.packs = @ \cup {PackKey(x)},
                        !.entries = Append(@, e), !.tok = Token(<<x, push[x].rebases>>)]
     IN /\ Put(e)
        /\ SetPush(x, [push[x] EXCEPT !.pc = "send", !.next = m, !.entry = e])
  /\ UNCHANGED <<now, man, net, comp, gc, reader, hw, top, acc, cache, restarts, forges, viol, hist, named>>

PushSend(x) ==
  /\ push[x].pc = "send"
  /\ IF now - push[x].start > D /\ Broken # "noCommitBound"
     THEN /\ SetPush(x, [push[x] EXCEPT !.pc = "done",
                           !.res = IF push[x].resends > 0 THEN "unknown" ELSE "failed"])
          /\ UNCHANGED net
     ELSE /\ net' = net \cup {[from |-> x, exp |-> push[x].snap, next |-> push[x].next, at |-> now]}
          /\ SetPush(x, [push[x] EXCEPT !.pc = "wait", !.landed = FALSE])
  /\ UNCHANGED <<now, obj, man, comp, gc, reader, hw, top, acc, cache, restarts, forges, viol, hist, named>>

\* The reply to an applied CAS can arrive long after the store applied it.
PushReply(x) ==
  /\ push[x].pc = "wait" /\ push[x].landed
  /\ LET p == push[x].pod
         seq == push[x].next.seq
     IN /\ hw' = IF Broken = "commitKeepsHighWater" THEN hw ELSE [hw EXCEPT ![p] = Max(@, seq)]
        /\ top' = [top EXCEPT ![p] = Max(@, seq)]
  /\ SetPush(x, [push[x] EXCEPT !.pc = "done", !.landed = FALSE, !.res = "ok"])
  /\ UNCHANGED <<now, obj, man, net, comp, gc, reader, acc, cache, restarts, forges, viol, hist, named>>

\* A 412 and a lost reply look the same to the writer, which reads back.
PushUnsure(x) ==
  /\ push[x].pc = "wait"
  /\ IF Broken = "deleteOn412"
     THEN /\ \E r \in net : r.from = x /\ r.next = push[x].next /\ man # r.exp
          /\ obj' = [k \in DOMAIN obj \ {push[x].entry, PackKey(x)} |-> obj[k]]
          /\ SetPush(x, [push[x] EXCEPT !.pc = "done", !.landed = FALSE, !.res = "conflict"])
     ELSE /\ SetPush(x, [push[x] EXCEPT !.pc = "back", !.landed = FALSE])
          /\ UNCHANGED obj
  /\ UNCHANGED <<now, man, net, comp, gc, reader, hw, top, acc, cache, restarts, forges, viol, hist, named>>

\* The rules of Spec 5 section 5, in its order, and the rebase of section 6.1.
PushReadBack(x) ==
  /\ push[x].pc = "judge"
  /\ LET p == push[x].pod
         m == push[x].m
         u == [push[x] EXCEPT !.m = M0, !.note = 0, !.floor = 0]
         Done(res) == SetPush(x, [u EXCEPT !.pc = "done", !.res = res])
         other == \E e \in Range(m.entries) : e[2] = u.snap.seq + 1 /\ e # u.entry
     IN IF ~Passes(p, push[x].note, m)
        THEN Done("unknown") /\ UNCHANGED <<hw, top, acc, viol>>
        ELSE /\ Accept(p, m)
             /\ viol' = viol \cup Faults(push[x].floor, m)
             /\ CASE u.entry \in Range(m.entries) -> Done("ok")
                  [] m = u.snap ->
                       IF u.resends = MaxResend THEN Done("unknown")
                       ELSE SetPush(x, [u EXCEPT !.pc = "send", !.resends = @ + 1])
                  [] m.seq = u.snap.seq \/ other ->
                       IF u.rebases < MaxRebase /\ (m.st[Ref(x)] = u.old \/ Broken = "noOldCheck")
                       THEN SetPush(x, [u EXCEPT !.pc = "entry", !.snap = m, !.resends = 0, !.rebases = @ + 1])
                       ELSE Done("conflict")
                  [] OTHER -> Done(IF Broken = "foldIsConflict" THEN "conflict" ELSE "unknown")
  /\ UNCHANGED <<now, obj, man, net, comp, gc, reader, cache, restarts, forges, hist, named>>

-----------------------------------------------------------------------------
\* A compaction, Spec 5 section 8. It may fold an entry of any age.

SetComp(x, rec) == comp' = [comp EXCEPT ![x] = rec]

Applies(x, m) ==
  LET c == comp[x] IN
  /\ m.ck = c.previous
  /\ c.replaced \subseteq m.packs
  /\ Len(m.entries) >= Len(c.folded)
  /\ SubSeq(m.entries, 1, Len(c.folded)) = c.folded

Compacted(x, m) ==
  LET c == comp[x] IN
  [m EXCEPT !.packs = IF c.replaced = {} THEN @ ELSE (@ \ c.replaced) \cup {PackKey(x)},
            !.entries = SubSeq(@, Len(c.folded) + 1, Len(@)),
            !.ck = c.ck, !.tok = Token(<<x, c.tries>>)]

CompSnapshot(x) ==
  /\ comp[x].pc = "idle"
  /\ \E n \in 0..Len(man.entries), replaced \in {{}, man.packs} :
       /\ Cardinality(replaced) # 1
       /\ n > 0 \/ replaced # {}
       /\ SetComp(x, [comp[x] EXCEPT !.pc = IF replaced = {} THEN "checkpoint" ELSE "pack",
                        !.snap = man, !.start = now, !.folded = SubSeq(man.entries, 1, n),
                        !.replaced = replaced, !.previous = man.ck])
  /\ UNCHANGED <<now, obj, man, net, push, gc, reader, hw, top, acc, cache, restarts, forges, viol, hist, named>>

CompPack(x) ==
  /\ comp[x].pc = "pack"
  /\ comp[x].replaced \subseteq DOMAIN obj
  /\ Put(PackKey(x))
  /\ SetComp(x, [comp[x] EXCEPT !.pc = "checkpoint", !.start = now])
  /\ UNCHANGED <<now, man, net, push, gc, reader, hw, top, acc, cache, restarts, forges, viol, hist, named>>

CompCheckpoint(x) ==
  /\ comp[x].pc = "checkpoint"
  /\ LET ck == CheckpointKey(x, comp[x].folded, comp[x].replaced, comp[x].previous) IN
     /\ Put(ck)
     /\ SetComp(x, [comp[x] EXCEPT !.pc = "send", !.ck = ck, !.ckTime = now])
  /\ UNCHANGED <<now, man, net, push, gc, reader, hw, top, acc, cache, restarts, forges, viol, hist, named>>

CompSend(x) ==
  /\ comp[x].pc = "send"
  /\ LET c == comp[x] IN
     IF \/ now - c.start > D
        \/ now - c.ckTime > C
        \/ ~Applies(x, c.snap) /\ Broken # "mergeAnyCheckpoint"
     THEN /\ SetComp(x, [c EXCEPT !.pc = "done"])
          /\ UNCHANGED net
     ELSE LET m == Compacted(x, c.snap) IN
          /\ net' = net \cup {[from |-> x, exp |-> c.snap, next |-> m, at |-> now]}
          /\ SetComp(x, [c EXCEPT !.pc = "wait", !.next = m])
  /\ UNCHANGED <<now, obj, man, push, gc, reader, hw, top, acc, cache, restarts, forges, viol, hist, named>>

\* Reads back after a 412 or a lost reply, and merges on the newer manifest.
CompReadBack(x) ==
  /\ comp[x].pc = "wait"
  /\ IF comp[x].ck \in Chain(man.ck) \/ comp[x].tries = MaxResend
     THEN SetComp(x, [comp[x] EXCEPT !.pc = "done"])
     ELSE SetComp(x, [comp[x] EXCEPT !.pc = "send", !.snap = man, !.tries = @ + 1])
  /\ UNCHANGED <<now, obj, man, net, push, gc, reader, hw, top, acc, cache, restarts, forges, viol, hist, named>>

-----------------------------------------------------------------------------
\* The store applies a CAS up to F after it was sent, whether or not the writer
\* still waits. The reply reaches a waiting writer, in PushReply for a push, or
\* is lost.

Apply(r) ==
  /\ man = r.exp
  /\ now - r.at <= F
  /\ SetManifest(r.next)
  /\ push' = IF r.from \in Pushes /\ push[r.from].pc = "wait" /\ push[r.from].next = r.next
             THEN [push EXCEPT ![r.from].landed = TRUE] ELSE push
  /\ \/ UNCHANGED comp
     \/ /\ r.from \in Compactions
        /\ comp[r.from].pc = "wait" /\ comp[r.from].next = r.next
        /\ SetComp(r.from, [comp[r.from] EXCEPT !.pc = "done"])
  /\ UNCHANGED <<now, obj, net, gc, reader, hw, top, acc, cache, restarts, forges, viol>>

-----------------------------------------------------------------------------
\* Garbage collection, Spec 3 section 7.

SetGC(x, rec) == gc' = [gc EXCEPT ![x] = rec]

GCClock(x) ==
  /\ gc[x].pc = "idle"
  /\ \E skew \in -S..S : SetGC(x, [gc[x] EXCEPT !.pc = "read", !.cutoff = now + skew - R])
  /\ UNCHANGED <<now, obj, man, net, push, comp, reader, hw, top, acc, cache, restarts, forges, viol, hist, named>>

GCRead(x) ==
  /\ gc[x].pc = "read"
  /\ Chain(man.ck) \subseteq DOMAIN obj
  /\ SetGC(x, [gc[x] EXCEPT !.pc = "list", !.live = Live(man), !.chain = Chain(man.ck)])
  /\ UNCHANGED <<now, obj, man, net, push, comp, reader, hw, top, acc, cache, restarts, forges, viol, hist, named>>

\* A replaced pack ages from the later of its own upload and the checkpoint
\* that replaced it, so a restored pack stays (ADR 0066).
GCList(x) ==
  /\ gc[x].pc = "list"
  /\ LET cutoff == IF Broken = "lateClock" THEN now + S - R ELSE gc[x].cutoff
         Since(k) ==
           LET cks == {ck \in gc[x].chain : k \in ck[4]}
               ckTime == obj[CHOOSE a \in cks : \A b \in cks : obj[a] >= obj[b]]
           IN IF cks = {} \/ Broken = "packOwnAge" THEN obj[k]
              ELSE IF obj[k] > ckTime THEN obj[k] ELSE ckTime
     IN SetGC(x, [gc[x] EXCEPT !.pc = "delete", !.live = {}, !.chain = {},
                    !.del = {k \in DOMAIN obj \ gc[x].live : Since(k) < cutoff}])
  /\ UNCHANGED <<now, obj, man, net, push, comp, reader, hw, top, acc, cache, restarts, forges, viol, hist, named>>

\* How long an object a manifest named stays readable after that.
Window == R - S - F - C

GCDelete(x) ==
  /\ gc[x].pc = "delete"
  /\ IF gc[x].del = {}
     THEN SetGC(x, G0) /\ UNCHANGED <<obj, viol>>
     ELSE \E k \in gc[x].del :
            /\ obj' = [q \in DOMAIN obj \ {k} |-> obj[q]]
            /\ SetGC(x, [gc[x] EXCEPT !.del = @ \ {k}])
            /\ viol' = IF k \in DOMAIN named /\ now - named[k] < Window
                       THEN viol \cup {"window"} ELSE viol
  /\ UNCHANGED <<now, man, net, push, comp, reader, hw, top, acc, cache, restarts, forges, hist, named>>

-----------------------------------------------------------------------------
\* A read through the cache: a guarded read of the target, then the cached
\* snapshot, or a reconcile under the repository's lock.

SetReader(x, rec) == reader' = [reader EXCEPT ![x] = rec]
Idle(x) == [R0 EXCEPT !.pod = reader[x].pod]

ReadTarget(x) ==
  /\ reader[x].pc = "idle"
  /\ SetReader(x, [reader[x] EXCEPT !.pc = "check", !.note = hw[reader[x].pod],
                                !.floor = top[reader[x].pod], !.m = man])
  /\ UNCHANGED <<now, obj, man, net, push, comp, gc, hw, top, acc, cache, restarts, forges, viol, hist, named>>

ReadCheck(x) ==
  /\ reader[x].pc = "check"
  /\ LET p == reader[x].pod
         m == reader[x].m
     IN IF Passes(p, reader[x].note, m)
        THEN /\ Accept(p, m)
             /\ viol' = viol \cup Faults(reader[x].floor, m)
             /\ SetReader(x, [reader[x] EXCEPT !.pc = "try", !.note = 0, !.floor = 0])
        ELSE /\ SetReader(x, Idle(x))
             /\ UNCHANGED <<hw, top, acc, viol>>
  /\ UNCHANGED <<now, obj, man, net, push, comp, gc, cache, restarts, forges, hist, named>>

ReadHighWater(x) ==
  /\ reader[x].pc = "try"
  /\ SetReader(x, [reader[x] EXCEPT !.pc = "serve", !.note = hw[reader[x].pod],
                                !.floor = top[reader[x].pod]])
  /\ UNCHANGED <<now, obj, man, net, push, comp, gc, hw, top, acc, cache, restarts, forges, viol, hist, named>>

\* Serves the cached snapshot if it is current, or takes the lock, which no other
\* reader on the pod may hold. A reader that waits for the lock stays in this step.
\* Under the lock it checks the cache again, with the high-water seq of that
\* moment. It starts over if the cache is current by then, and otherwise reads the
\* manifest for a reconcile.
ReadServe(x) ==
  /\ reader[x].pc = "serve"
  /\ LET p == reader[x].pod
         s == cache[p]
         Current(note) == /\ s # NoMan
                          /\ s.seq >= note \/ Broken = "staleCache"
                          /\ s = reader[x].m \/ s.seq > reader[x].m.seq
     IN \/ /\ Current(reader[x].note)
           /\ SetReader(x, Idle(x))
           /\ viol' = IF s.seq < reader[x].floor THEN viol \cup {"stale"} ELSE viol
        \/ /\ \A y \in Readers : reader[y].pod = p => reader[y].pc # "lock"
           /\ SetReader(x, IF Current(hw[p])
                           THEN [reader[x] EXCEPT !.pc = "try", !.note = 0, !.floor = 0]
                           ELSE [reader[x] EXCEPT !.pc = "lock", !.note = hw[p], !.floor = top[p], !.m = man, !.at = now])
           /\ UNCHANGED viol
  /\ UNCHANGED <<now, obj, man, net, push, comp, gc, hw, top, acc, cache, restarts, forges, hist, named>>

ReadReconcile(x) ==
  /\ reader[x].pc = "lock"
  /\ LET p == reader[x].pod
         m == reader[x].m
         found == m.packs \subseteq DOMAIN obj
     IN IF Passes(p, reader[x].note, m)
        THEN /\ Accept(p, m)
             /\ viol' = viol \cup Faults(reader[x].floor, m) \cup
                        (IF ~found /\ now - reader[x].at < Window THEN {"lostPack"} ELSE {})
             /\ cache' = [cache EXCEPT ![p] = IF found THEN m ELSE NoMan]
             /\ SetReader(x, IF found THEN [reader[x] EXCEPT !.pc = "try", !.note = 0, !.floor = 0, !.at = 0] ELSE Idle(x))
        ELSE /\ SetReader(x, Idle(x))
             /\ UNCHANGED <<hw, top, acc, cache, viol>>
  /\ UNCHANGED <<now, obj, man, net, push, comp, gc, restarts, forges, hist, named>>

-----------------------------------------------------------------------------
\* The environment.

Tick ==
  /\ now < MaxTime
  /\ now' = now + 1
  /\ UNCHANGED <<obj, man, net, push, comp, gc, reader, hw, top, acc, cache, restarts, forges, viol, hist, named>>

\* A pod loses its memory and its cache. Its pushes stop, but a CAS they sent
\* stays in net.
Restart(p) ==
  /\ restarts < MaxRestart
  /\ restarts' = restarts + 1
  /\ hw' = [hw EXCEPT ![p] = 0]
  /\ top' = [top EXCEPT ![p] = 0]
  /\ acc' = [acc EXCEPT ![p] = NoMan]
  /\ cache' = [cache EXCEPT ![p] = NoMan]
  /\ push' = [x \in Pushes |->
                IF push[x].pod = p /\ push[x].pc \notin {"idle", "fetched", "done"}
                THEN [push[x] EXCEPT !.pc = "done", !.landed = FALSE, !.res = "crashed"] ELSE push[x]]
  /\ reader' = [x \in Readers |-> IF reader[x].pod = p THEN Idle(x) ELSE reader[x]]
  /\ UNCHANGED <<now, obj, man, net, comp, gc, forges, viol, hist, named>>

\* A checkpoint that isn't in the bucket.
MissingCheckpoint == CheckpointKey("missing", <<InitEntry>>, {}, None)

\* The bucket writer of ADR 0052. It can't sign an entry.
Forge ==
  /\ forges < MaxForge
  /\ forges' = forges + 1
  /\ \/ \E m \in hist : m # man /\ SetManifest(m)
     \/ \E seq \in 1..(man.seq + 1),
           entries \in {<<>>} \cup {<<k>> : k \in {q \in DOMAIN obj : q[1] = "entry"}},
           ck \in {None, MissingCheckpoint} \cup {q \in DOMAIN obj : q[1] = "checkpoint"},
           st \in [Refs -> Pushes \cup {"init"}] :
          SetManifest([seq |-> seq, st |-> st, packs |-> man.packs, entries |-> entries,
                       ck |-> ck, tok |-> Token(<<"forge", forges>>)])
  /\ UNCHANGED <<now, obj, net, push, comp, gc, reader, hw, top, acc, cache, restarts, viol>>

Next ==
  \/ \E x \in Pushes : \/ PushFetch(x) \/ PushGet(x) \/ PushSnapshot(x) \/ PushPack(x)
                       \/ PushEntry(x) \/ PushSend(x) \/ PushReply(x) \/ PushUnsure(x)
                       \/ PushReadBack(x)
  \/ \E x \in Compactions : \/ CompSnapshot(x) \/ CompPack(x) \/ CompCheckpoint(x)
                            \/ CompSend(x) \/ CompReadBack(x)
  \/ \E r \in net : Apply(r)
  \/ \E x \in GCs : GCClock(x) \/ GCRead(x) \/ GCList(x) \/ GCDelete(x)
  \/ \E x \in Readers : \/ ReadTarget(x) \/ ReadCheck(x) \/ ReadHighWater(x)
                        \/ ReadServe(x) \/ ReadReconcile(x)
  \/ \E p \in Pods : Restart(p)
  \/ Tick
  \/ Forge

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* Properties that need an honest store.

EntriesOf(x) == {e \in Listed(man) : e[3] = x}

AckKept      == \A x \in Pushes : push[x].res = "ok" => EntriesOf(x) # {}
FailedAbsent == \A x \in Pushes : push[x].res \in {"stale", "conflict", "failed"} => EntriesOf(x) = {}
OncePerPush  == \A x \in Pushes : Cardinality(EntriesOf(x)) <= 1
OnePerSeq    == /\ {e[2] : e \in Listed(man)} = 1..man.seq
                /\ Cardinality(Listed(man)) = man.seq

\* Each push changed only its own ref, from the old OID its client sent.
RefChain ==
  \A e \in Listed(man) : e[3] \in Pushes =>
    \E prev \in Listed(man) :
      /\ prev[2] = e[2] - 1
      /\ prev[5][Ref(e[3])] = push[e[3]].old
      /\ e[5] = [prev[5] EXCEPT ![Ref(e[3])] = e[3]]

LiveExists   == Live(man) \subseteq DOMAIN obj
HeadSigned   == HeadEntry(man) # None /\ HeadEntry(man)[5] = man.st
WindowKept   == "window" \notin viol
ReadInWindow == "lostPack" \notin viol
CacheFresh   == "stale" \notin viol

\* Properties that also hold with a bucket writer.

NoRollback   == "rollback" \notin viol
NoForgery    == "forged" \notin viol
=============================================================================
