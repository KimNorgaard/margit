---------------------------- MODULE MargitTrace ----------------------------
(***************************************************************************)
(* Checks a history recorded from the Go code against the transitions of   *)
(* Margit. internal/wal/conformance_e2e_test.go writes the module History, *)
(* which holds:                                                            *)
(*                                                                         *)
(* Log          the store requests, each with the push that sent it        *)
(* Info         push -> its pod, the pod's push before it, the old value   *)
(*              its client sent, and its result                            *)
(* FirstVersion the version of the manifest the history starts from        *)
(* FirstPack, FirstEntry  the keys that manifest names                     *)
(* OneRef       TRUE if every push moves the same ref                      *)
(*                                                                         *)
(* TLC accepts a history by finding a state that violates NotAccepted.     *)
(***************************************************************************)
EXTENDS Margit, History

TracePushes == DOMAIN Info
TracePods == {Info[x].pod : x \in DOMAIN Info}

VARIABLES
  done,   \* requests that took effect
  ver,    \* manifest version -> the model's manifest
  sent,   \* CAS request -> the CAS in net
  objs,   \* object key -> the model's key
  head    \* push -> the manifest whose head entry it read last

traceVars == <<vars, done, ver, sent, objs, head>>
Logged == 1..Len(Log)
With(f, k, v) == [q \in DOMAIN f \cup {k} |-> IF q = k THEN v ELSE f[q]]

\* A request takes effect after every request that ended before it started.
\* Requests that overlap may take effect in any order.
Before == [i \in Logged |-> {j \in Logged : Log[j].end < Log[i].start}]
Mine == [x \in Pushes |-> {i \in Logged : Log[i].push = x}]
Ready(i) == i \notin done /\ Before[i] \subseteq done

\* The pushes are set before Init, which would try every pod for each.
TraceInit ==
  /\ push = [x \in Pushes |-> [P0 EXCEPT !.pod = Info[x].pod]]
  /\ Init
  /\ done = {}
  /\ ver = [v \in {FirstVersion} |-> M0]
  /\ sent = [i \in {} |-> 0]
  /\ objs = [k \in {FirstPack, FirstEntry} |-> IF k = FirstPack THEN PackKey("init") ELSE InitEntry]
  /\ head = [x \in Pushes |-> NoMan]

\* The manifest a request carries is the one the model's push built.
Matches(c, m) ==
  /\ c.seq = m.seq
  /\ c.refs = m.st
  /\ c.signed
  /\ Range(c.packs) \cup Range(c.entries) \subseteq DOMAIN objs
  /\ Len(c.packs) = Cardinality(m.packs)
  /\ {objs[k] : k \in Range(c.packs)} = m.packs
  /\ [n \in 1..Len(c.entries) |-> objs[c.entries[n]]] = m.entries

-----------------------------------------------------------------------------
\* Steps inside the pod. The log doesn't show them.

\* The guard reads the head entry of every version it hasn't accepted yet.
Known(x) == push[x].m = acc[push[x].pod]

Silent(x) ==
  /\ \/ /\ man.st[Ref(x)] = Info[x].old
        /\ PushFetch(x)
     \/ /\ push[x].pc \in {"snap", "judge"}
        /\ Known(x) \/ head[x] = push[x].m
        /\ PushSnapshot(x) \/ PushReadBack(x)
     \/ \* The reply to an applied CAS was lost.
        /\ \E i \in Mine[x] \cap DOMAIN sent : i \in done
        /\ Mine[x] \cap DOMAIN sent \subseteq done
        /\ PushUnsure(x)
  /\ UNCHANGED <<done, ver, sent, objs, head>>

-----------------------------------------------------------------------------
\* Steps that a request shows.

Take(i) == done' = done \cup {i}
OK(r) == r.store = 200 /\ r.client = 200

GetManifest(i) ==
  LET r == Log[i] IN
  /\ r.op = "get manifest" /\ OK(r)
  /\ r.version \in DOMAIN ver /\ ver[r.version] = man
  /\ IF push[r.push].pc # "fetched" \/ Info[r.push].prev = "" THEN TRUE
     ELSE push[Info[r.push].prev].pc = "done"
  /\ PushGet(r.push)
  /\ Take(i) /\ UNCHANGED <<ver, sent, objs, head>>

\* The model reads immutable objects in the step that uses them.
GetEntry(i) ==
  LET r == Log[i] IN
  /\ r.op = "get entry" /\ OK(r)
  /\ push[r.push].pc \in {"snap", "judge"} /\ ~Known(r.push)
  /\ r.key \in DOMAIN objs /\ objs[r.key] = HeadEntry(push[r.push].m)
  /\ head' = [head EXCEPT ![r.push] = push[r.push].m]
  /\ Take(i) /\ UNCHANGED <<vars, ver, sent, objs>>

\* A pack and its index are one object, which exists once the index does.
PutPack(i) ==
  LET r == Log[i] IN
  /\ r.op = "put pack" /\ OK(r)
  /\ push[r.push].pc = "pack" /\ r.key \notin DOMAIN objs
  /\ objs' = With(objs, r.key, PackKey(r.push))
  /\ Take(i) /\ UNCHANGED <<vars, ver, sent, head>>

PutIndex(i) ==
  LET r == Log[i] IN
  /\ r.op = "put index" /\ OK(r)
  /\ r.key \in DOMAIN objs /\ objs[r.key] = PackKey(r.push)
  /\ PushPack(r.push)
  /\ Take(i) /\ UNCHANGED <<ver, sent, objs, head>>

PutEntry(i) ==
  LET r == Log[i] IN
  /\ r.op = "put entry" /\ OK(r)
  /\ r.key \notin DOMAIN objs
  /\ PushEntry(r.push)
  /\ objs' = With(objs, r.key, push'[r.push].entry)
  /\ Take(i) /\ UNCHANGED <<ver, sent, head>>

\* A CAS takes two steps, because others can act between the send and the store.
Send(i) ==
  LET r == Log[i] IN
  /\ r.op = "cas" /\ i \notin DOMAIN sent
  /\ PushSend(r.push)
  /\ \E c \in net' :
       /\ c.from = r.push /\ c.next = push[r.push].next
       /\ r.ifMatch \in DOMAIN ver /\ c.exp = ver[r.ifMatch]
       /\ Matches(r.manifest, c.next)
       /\ sent' = With(sent, i, c)
  /\ UNCHANGED <<done, ver, objs, head>>

Applied(i) ==
  LET r == Log[i] IN
  /\ r.op = "cas" /\ i \in DOMAIN sent /\ r.store = 200
  /\ r.version \notin DOMAIN ver
  /\ Apply(sent[i])
  /\ (push'[r.push].pc = "done") = (r.client = 200)
  /\ ver' = With(ver, r.version, man')
  /\ Take(i) /\ UNCHANGED <<sent, objs, head>>

\* The store refused the CAS, or never got it.
NotApplied(i) ==
  LET r == Log[i] IN
  /\ r.op = "cas" /\ i \in DOMAIN sent /\ r.client # 200
  /\ \/ r.store = 412 /\ man # sent[i].exp
     \/ r.store = 0
  /\ PushUnsure(r.push)
  /\ Take(i) /\ UNCHANGED <<ver, sent, objs, head>>

-----------------------------------------------------------------------------
\* Only an applied CAS can disable another push's step, so every other step is
\* taken as soon as it can be, in one order. This holds while each pod runs one
\* push at a time and nothing deletes objects.

Local(x) ==
  \/ Silent(x)
  \/ \E i \in Mine[x] :
       /\ Ready(i)
       /\ \/ GetManifest(i) \/ GetEntry(i) \/ PutPack(i) \/ PutIndex(i)
          \/ PutEntry(i) \/ Send(i) \/ NotApplied(i)

TraceNext ==
  LET enabled == {x \in Pushes : ENABLED Local(x)} IN
  IF enabled # {} THEN Local(CHOOSE x \in enabled : TRUE)
  ELSE \E i \in Logged : Ready(i) /\ Applied(i)

TraceSpec == TraceInit /\ [][TraceNext]_traceVars

NotAccepted ==
  \/ done # Logged
  \/ \E x \in Pushes : push[x].pc # "done" \/ push[x].res # Info[x].result
=============================================================================
