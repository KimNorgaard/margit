---------------------------- MODULE MargitTrace ----------------------------
(***************************************************************************)
(* Checks a history recorded from the Go code against the transitions of   *)
(* Margit. internal/wal/conformance_e2e_test.go writes the module History, *)
(* which holds:                                                            *)
(*                                                                         *)
(* Log          the store requests, pod restarts, clock ticks and clock    *)
(*              reads of GC, each with its actor, which is a push, a       *)
(*              compaction, a read, a GC run, a restarted pod or the clock *)
(* PushInfo, CompInfo, ReadInfo, GCInfo  what each actor did, with its     *)
(*              result. An actor starts after the actors in its after set  *)
(*              returned. A GC run has the runs before it on its pod       *)
(* FirstVersion the version of the manifest the history starts from        *)
(* FirstObjects object key -> <<"pack", name>> or <<"entry">>, for the     *)
(*              objects that manifest names                                *)
(* OneRef       TRUE if every push moves the same ref                      *)
(*                                                                         *)
(* TLC accepts a history by finding a state that violates NotAccepted.     *)
(***************************************************************************)
EXTENDS Margit, History

TracePushes == DOMAIN PushInfo
TraceCompactions == DOMAIN CompInfo
TraceReaders == DOMAIN ReadInfo
TraceGCs == DOMAIN GCInfo
TracePods == {PushInfo[x].pod : x \in TracePushes} \cup {ReadInfo[x].pod : x \in TraceReaders}
TraceInitPacks == {k \in {FirstObjects[q] : q \in DOMAIN FirstObjects} : k[1] = "pack"}
Logged == 1..Len(Log)
TraceRestarts == Cardinality({i \in Logged : Log[i].op = "restart"})
TraceTicks == Cardinality({i \in Logged : Log[i].op = "tick"})

VARIABLES
  done,    \* requests that took effect
  ver,     \* manifest version -> the model's manifest
  sent,    \* CAS request -> the CAS in net
  objs,    \* object key -> the model's key
  fetched, \* reader or compaction -> the pack files it downloaded
           \* GC run -> the checkpoints it read and the objects it deleted
  served,  \* reader -> the manifest its result is from
           \* GC run -> the manifest it read
  trusted  \* pod -> the manifests whose head entry it read since it started

extra == <<ver, sent, objs, fetched, served, trusted>>
traceVars == <<vars, done, extra>>
With(f, k, v) == [q \in DOMAIN f \cup {k} |-> IF q = k THEN v ELSE f[q]]

\* A request takes effect after every request that ended before it started.
\* Requests that overlap may take effect in any order.
Before == [i \in Logged |-> {j \in Logged : Log[j].end < Log[i].start}]
Mine == [x \in Pushes \cup Compactions \cup Readers \cup GCs |-> {i \in Logged : Log[i].actor = x}]
Ready(i) == i \notin done /\ Before[i] \subseteq done

PodOf(x) == IF x \in Pushes THEN PushInfo[x].pod ELSE ReadInfo[x].pod
Finished(x) == IF x \in Pushes THEN push[x].pc = "done" ELSE served[x] # NoMan
MayStart(x) == \A y \in (IF x \in Pushes THEN PushInfo[x].after ELSE ReadInfo[x].after) : Finished(y)

\* The actors are set before Init, which would try every pod for each.
TraceInit ==
  /\ push = [x \in Pushes |-> [P0 EXCEPT !.pod = PushInfo[x].pod]]
  /\ reader = [x \in Readers |-> [R0 EXCEPT !.pod = ReadInfo[x].pod]]
  /\ Init
  /\ done = {}
  /\ ver = [v \in {FirstVersion} |-> M0]
  /\ sent = [i \in {} |-> 0]
  /\ objs = [k \in DOMAIN FirstObjects |-> IF FirstObjects[k][1] = "pack" THEN FirstObjects[k] ELSE InitEntry]
  /\ fetched = [x \in Readers \cup Compactions \cup GCs |-> {}]
  /\ served = [x \in Readers \cup GCs |-> NoMan]
  /\ trusted = [p \in Pods |-> {}]

Named(keys) == {objs[k] : k \in Range(keys)}
NamedSeq(keys) == [n \in 1..Len(keys) |-> objs[keys[n]]]
Checkpoint(key) == IF key = "" THEN None ELSE objs[key]
Exist(keys) == keys \ {""} \subseteq DOMAIN objs

\* The manifest a request carries is the one the model's actor built.
Matches(c, m) ==
  /\ c.seq = m.seq
  /\ c.refs = m.st
  /\ c.signed
  /\ Exist(Range(c.packs) \cup Range(c.entries) \cup {c.checkpoint})
  /\ Len(c.packs) = Cardinality(m.packs)
  /\ Named(c.packs) = m.packs
  /\ NamedSeq(c.entries) = m.entries
  /\ Checkpoint(c.checkpoint) = m.ck

-----------------------------------------------------------------------------
\* Steps inside a process. The log doesn't show them.

\* The guard reads the head entry of every version it hasn't accepted yet, for
\* whichever of the pod's requests comes first. An actor sends one request at a
\* time, so the check waits for the reads that the log has before the next step.
Reading(x) ==
  LET left == Mine[x] \ done IN
  left # {} /\ Log[CHOOSE i \in left : \A j \in left : i <= j].op \in {"get entry", "get checkpoint"}
Checked(x, m) == ~Reading(x) /\ m \in trusted[PodOf(x)]

\* Every CAS of an actor took effect or failed. The client got the status of the
\* last one, or 0.
Settled(x) == Mine[x] \cap DOMAIN sent \subseteq done
LastStatus(x) ==
  LET cases == Mine[x] \cap DOMAIN sent IN Log[CHOOSE i \in cases : \A j \in cases : i >= j].client

SilentPush(x) ==
  \/ /\ man.st[Ref(x)] = PushInfo[x].old
     /\ PushFetch(x)
     /\ UNCHANGED <<done, extra>>
  \/ /\ push[x].pc \in {"snap", "judge"} /\ Checked(x, push[x].m)
     /\ PushSnapshot(x) \/ PushReadBack(x)
     /\ UNCHANGED <<done, extra>>
  \/ /\ push[x].pc = "wait" /\ Settled(x)
     /\ IF LastStatus(x) = 200 THEN PushReply(x) ELSE PushUnsure(x)
     /\ UNCHANGED <<done, extra>>

\* A compaction that no longer applies stops without a CAS.
SilentComp(x) ==
  /\ CompSend(x) /\ comp'[x].pc = "done"
  /\ UNCHANGED <<done, extra>>

SilentRead(x) ==
  \/ /\ reader[x].pc = "check" /\ Checked(x, reader[x].m)
     /\ ReadCheck(x) /\ reader'[x].pc = "try"
     /\ UNCHANGED <<done, extra>>
  \/ ReadHighWater(x) /\ UNCHANGED <<done, extra>>
  \/ \* Serves the cached files, once the log has nothing more from this read.
     /\ reader[x].pc = "serve" /\ Mine[x] \subseteq done
     /\ ReadInfo[x].served \in DOMAIN ver
     /\ cache[PodOf(x)] = ver[ReadInfo[x].served]
     /\ ReadServe(x) /\ reader'[x].pc = "idle"
     /\ served' = [served EXCEPT ![x] = cache[PodOf(x)]]
     /\ UNCHANGED <<done, ver, sent, objs, fetched, trusted>>

Downloaded(x, packs) == {<<op, k>> : op \in {"get pack", "get index"}, k \in packs} \subseteq fetched[x]

\* A reconcile downloads the packs that the last one didn't leave on disk.
Reconcile(x) ==
  /\ reader[x].pc = "lock" /\ Checked(x, reader[x].m)
  /\ LET old == cache[PodOf(x)]
         disk == IF old = NoMan THEN {} ELSE old.packs
     IN Downloaded(x, reader[x].m.packs \ disk)
  /\ ReadReconcile(x) /\ reader'[x].pc = "try"
  /\ UNCHANGED <<done, extra>>

-----------------------------------------------------------------------------
\* Steps that a request shows.

Take(i) == done' = done \cup {i}
OK(r) == r.store = r.client /\ r.store \in {200, 204}
IsCurrent(r) == OK(r) /\ r.version \in DOMAIN ver /\ ver[r.version] = man

GetManifest(i) ==
  LET r == Log[i] x == r.actor IN
  /\ r.op = "get manifest" /\ IsCurrent(r)
  /\ \/ x \in Pushes /\ (push[x].pc = "fetched" => MayStart(x)) /\ PushGet(x)
     \/ x \in Readers /\ served[x] = NoMan /\ MayStart(x) /\ ReadTarget(x)
     \/ \* The log shows later what the compaction chose to fold.
        /\ x \in Compactions /\ CompSnapshot(x)
        /\ Len(comp'[x].folded) = CompInfo[x].folded
        /\ (comp'[x].replaced # {}) = CompInfo[x].repacked
     \/ x \in Compactions /\ Settled(x) /\ CompReadBack(x)
  /\ Take(i) /\ UNCHANGED extra

\* A reader got the cache's lock, and the cache still isn't current. The model
\* has no such step once another reader's reconcile made it current, so a history
\* where a queued reader reads the manifest anyway is rejected. A reader that
\* starts over instead sends nothing. The trace needs no step for that, because a
\* snapshot at or above the pod's high-water seq is also at or above the one the
\* reader noted, so SilentRead can serve it.
LockAndGet(i) ==
  LET r == Log[i] x == r.actor IN
  /\ r.op = "get manifest" /\ IsCurrent(r) /\ x \in Readers
  /\ ReadServe(x) /\ reader'[x].pc = "lock"
  /\ Take(i) /\ UNCHANGED extra

\* The model reads immutable objects in the step that uses them.
GetImmutable(i) ==
  LET r == Log[i] x == r.actor IN
  /\ OK(r) /\ r.key \in DOMAIN objs /\ objs[r.key] \in DOMAIN obj
  /\ LET k == objs[r.key]
         m == IF x \in Pushes THEN push[x].m ELSE reader[x].m
         checking == \/ x \in Pushes /\ push[x].pc \in {"snap", "judge"}
                     \/ x \in Readers /\ reader[x].pc \in {"check", "lock"}
     IN \/ /\ r.op = "get entry" /\ checking /\ k = HeadEntry(m)
           /\ trusted' = [trusted EXCEPT ![PodOf(x)] = @ \cup {m}]
           /\ UNCHANGED fetched
        \/ /\ r.op = "get checkpoint"
           /\ \/ checking /\ k \in Chain(m.ck)
              \/ x \in Compactions /\ comp[x].tries > 0 /\ k[1] = "checkpoint"
              \/ x \in Compactions /\ comp[x].pc = "done" /\ k[1] = "checkpoint"
           /\ UNCHANGED <<trusted, fetched>>
        \/ /\ r.op = "get checkpoint"
           /\ x \in GCs /\ served[x] # NoMan /\ k \in Chain(served[x].ck)
           /\ fetched' = [fetched EXCEPT ![x] = @ \cup {k}]
           /\ UNCHANGED trusted
        \/ /\ r.op \in {"get pack", "get index"}
           /\ \/ x \in Readers /\ reader[x].pc = "lock" /\ k \in m.packs
              \/ x \in Compactions /\ comp[x].pc = "pack" /\ k \in comp[x].replaced
           /\ fetched' = [fetched EXCEPT ![x] = @ \cup {<<r.op, k>>}]
           /\ UNCHANGED trusted
  /\ Take(i) /\ UNCHANGED <<vars, ver, sent, objs, served>>

\* A pack and its index are one object, which exists once the index does. A
\* compaction first downloads every pack that its own replaces.
PutPack(i) ==
  LET r == Log[i] x == r.actor IN
  /\ r.op = "put pack" /\ OK(r) /\ r.key \notin DOMAIN objs
  /\ \/ x \in Pushes /\ push[x].pc = "pack"
     \/ x \in Compactions /\ comp[x].pc = "pack" /\ Downloaded(x, comp[x].replaced)
  /\ objs' = With(objs, r.key, PackKey(x))
  /\ Take(i) /\ UNCHANGED <<vars, ver, sent, fetched, served, trusted>>

PutIndex(i) ==
  LET r == Log[i] x == r.actor IN
  /\ r.op = "put index" /\ OK(r)
  /\ r.key \in DOMAIN objs /\ objs[r.key] = PackKey(x)
  /\ (x \in Pushes /\ PushPack(x)) \/ (x \in Compactions /\ CompPack(x))
  /\ Take(i) /\ UNCHANGED extra

PutEntry(i) ==
  LET r == Log[i] x == r.actor IN
  /\ r.op = "put entry" /\ OK(r) /\ r.key \notin DOMAIN objs
  /\ x \in Pushes /\ PushEntry(x)
  /\ objs' = With(objs, r.key, push'[x].entry)
  /\ Take(i) /\ UNCHANGED <<ver, sent, fetched, served, trusted>>

PutCheckpoint(i) ==
  LET r == Log[i] x == r.actor c == r.checkpoint IN
  /\ r.op = "put checkpoint" /\ OK(r) /\ r.key \notin DOMAIN objs
  /\ x \in Compactions /\ CompCheckpoint(x)
  /\ Exist(Range(c.entries) \cup Range(c.replaced) \cup {c.previous})
  /\ comp'[x].ck = CheckpointKey(x, NamedSeq(c.entries), Named(c.replaced), Checkpoint(c.previous))
  /\ objs' = With(objs, r.key, comp'[x].ck)
  /\ Take(i) /\ UNCHANGED <<ver, sent, fetched, served, trusted>>

\* A CAS takes two steps, because others can act between the send and the store.
Send(i) ==
  LET r == Log[i] x == r.actor IN
  /\ r.op = "cas" /\ i \notin DOMAIN sent
  /\ (x \in Pushes /\ PushSend(x)) \/ (x \in Compactions /\ CompSend(x))
  /\ \E c \in net' :
       /\ c.from = x
       /\ c.next = IF x \in Pushes THEN push[x].next ELSE comp'[x].next
       /\ r.ifMatch \in DOMAIN ver /\ c.exp = ver[r.ifMatch]
       /\ Matches(r.manifest, c.next)
       /\ sent' = With(sent, i, c)
  /\ UNCHANGED <<done, ver, objs, fetched, served, trusted>>

\* A compaction gets the reply in the same step.
Applied(i) ==
  LET r == Log[i] IN
  /\ r.op = "cas" /\ i \in DOMAIN sent /\ r.store = 200
  /\ r.version \notin DOMAIN ver
  /\ Apply(sent[i])
  /\ r.actor \in Compactions => (comp' # comp) = (r.client = 200)
  /\ ver' = With(ver, r.version, man')
  /\ Take(i) /\ UNCHANGED <<sent, objs, fetched, served, trusted>>

\* The store refused the CAS, or never got it.
NotApplied(i) ==
  LET r == Log[i] IN
  /\ r.op = "cas" /\ i \in DOMAIN sent /\ r.client # 200
  /\ \/ r.store = 412 /\ man # sent[i].exp
     \/ r.store = 0
  /\ Take(i) /\ UNCHANGED <<vars, extra>>

\* A pod died with the pushes that were running, whose CASes may still land.
RestartPod(i) ==
  LET r == Log[i]
      p == r.actor
      old == {x \in Pushes \cup Readers : PodOf(x) = p /\ x \in r.after}
  IN
  /\ r.op = "restart" /\ Ready(i)
  /\ \A x \in old : Finished(x) \/ (x \in Pushes /\ PushInfo[x].result = "crashed" /\ Mine[x] \subseteq done \cup DOMAIN sent)
  /\ Restart(p)
  /\ trusted' = [trusted EXCEPT ![p] = {}]
  /\ Take(i) /\ UNCHANGED <<ver, sent, objs, fetched, served>>

-----------------------------------------------------------------------------
\* Garbage collection. The model walks the chain in the step that reads the
\* manifest. The log shows it later, which is the same because the chain is
\* immutable.

Tock(i) == Log[i].op = "tick" /\ Ready(i) /\ Tick /\ Take(i) /\ UNCHANGED extra

GCReadClock(i) ==
  /\ Log[i].op = "read clock" /\ GCClock(Log[i].actor)
  /\ Take(i) /\ UNCHANGED extra

GCGetManifest(i) ==
  LET r == Log[i] IN
  /\ r.op = "get manifest" /\ IsCurrent(r) /\ r.actor \in GCs /\ GCRead(r.actor)
  /\ served' = [served EXCEPT ![r.actor] = man]
  /\ Take(i) /\ UNCHANGED <<ver, sent, objs, fetched, trusted>>

GCListAll(i) ==
  /\ Log[i].op = "list" /\ OK(Log[i]) /\ GCList(Log[i].actor)
  /\ Take(i) /\ UNCHANGED extra

\* Only an operator changes an object between the two listings, and the model has
\* none.
GCListAgain(i) ==
  /\ Log[i].op = "list again" /\ OK(Log[i]) /\ gc[Log[i].actor].pc = "delete"
  /\ Take(i) /\ UNCHANGED <<vars, extra>>

Walked(x) == Chain(served[x].ck) \subseteq UNION {fetched[y] : y \in {x} \cup GCInfo[x].earlier}

\* The first half of a pack that goes is the delete of the pack. GC may leave
\* objects that the model's GC would delete.
Delete(i) ==
  LET r == Log[i] x == r.actor IN
  /\ r.op = "delete" /\ OK(r) /\ r.key \in DOMAIN objs /\ Walked(x)
  /\ LET k == objs[r.key] IN
     IF k[1] = "pack" /\ k \in fetched[x] THEN UNCHANGED <<vars, fetched>>
     ELSE /\ k \in gc[x].del /\ GCDelete(x) /\ gc'[x].del = gc[x].del \ {k}
          /\ fetched' = [fetched EXCEPT ![x] = @ \cup {k}]
  /\ Take(i) /\ UNCHANGED <<ver, sent, objs, served, trusted>>

-----------------------------------------------------------------------------
\* A step can disable one of another actor in four ways: it replaces the manifest
\* or a pod's cache, takes a cache's lock, raises a high-water seq that a read is
\* about to note, or deletes an object. TLC tries every order of these steps.
\* Every other step stays possible until it is taken, so one order of those is
\* enough. The clock ticks only while no push, compaction or read runs.

Local(x) ==
  \/ x \in Pushes /\ SilentPush(x)
  \/ x \in Compactions /\ SilentComp(x)
  \/ x \in Readers /\ SilentRead(x)
  \/ \E i \in Mine[x] :
       /\ x \in GCs /\ Ready(i)
       /\ GCReadClock(i) \/ GCGetManifest(i) \/ GCListAll(i) \/ GCListAgain(i) \/ GetImmutable(i)
  \/ \E i \in Mine[x] :
       /\ x \notin GCs /\ Ready(i)
       /\ \/ GetManifest(i) \/ GetImmutable(i) \/ PutPack(i) \/ PutIndex(i)
          \/ PutEntry(i) \/ PutCheckpoint(i) \/ Send(i) \/ NotApplied(i)

Raises(x) ==
  /\ hw' # hw
  /\ \E y \in Readers \ {x} : served[y] = NoMan /\ x \notin ReadInfo[y].after

Racing ==
  \/ \E x \in Pushes \cup Readers : Local(x) /\ Raises(x)
  \/ \E i \in Logged : Ready(i) /\ (Applied(i) \/ LockAndGet(i) \/ Delete(i))
  \/ \E x \in Readers : Reconcile(x)

TraceNext ==
  LET actors == {x \in Pushes \cup Compactions \cup Readers \cup GCs : ENABLED (Local(x) /\ ~Raises(x))}
      restarting == {i \in Logged : ENABLED RestartPod(i)}
      ticking == {i \in Logged : ENABLED Tock(i)}
  IN CASE actors # {} -> LET x == CHOOSE x \in actors : TRUE IN Local(x) /\ ~Raises(x)
       [] actors = {} /\ restarting # {} -> RestartPod(CHOOSE i \in restarting : TRUE)
       [] actors = {} /\ restarting = {} /\ ticking # {} -> Tock(CHOOSE i \in ticking : TRUE)
       [] OTHER -> Racing

TraceSpec == TraceInit /\ [][TraceNext]_traceVars

\* A checkpoint that landed stays on the chain.
Landed(x) == comp[x].ck \in Chain(man.ck)

NotAccepted ==
  \/ done # Logged
  \/ \E x \in Pushes : push[x].pc # "done" \/ push[x].res # PushInfo[x].result
  \/ \E x \in Readers : served[x] = NoMan
  \/ \E x \in GCs : gc[x].pc # "delete" \/ ~Walked(x)
  \/ \E x \in Compactions :
       \/ comp[x].pc # "done"
       \/ CompInfo[x].result = "ok" /\ ~Landed(x)
       \/ CompInfo[x].result = "conflict" /\ Landed(x)
=============================================================================
