------------------------------ MODULE Sessions ------------------------------
(***************************************************************************)
(* Logout and garbage collection of one browser session. The rules are in  *)
(* docs/adr/0075-browser-sessions.md. The session is created at tick 0.    *)
(***************************************************************************)
EXTENDS Integers

CONSTANTS
  Ends,     \* logout requests
  MaxTime,  \* last tick of the store's clock

  \* Ticks. A session lasts L from the time in its ULID, and GC retains an
  \* object for R. A pod's clock is at most S ahead of or behind the store's.
  \* The store applies a marker PUT at most F after the pod checked the record.
  L, R, S, F,

  Broken    \* the rule to break on purpose, or "none"

VARIABLES
  now,      \* the store's clock
  expires,  \* the expiry in the record
  rec,      \* LastModified of the record, or Absent
  mark,     \* LastModified of the logout marker, or Absent
  end,      \* logout requests
  ended,    \* TRUE once a logout was confirmed
  gc

vars == <<now, expires, rec, mark, end, ended, gc>>

Absent == -1
Skew == -S..S
G0 == [pc |-> "idle", clock |-> 0, found |-> FALSE, oldRec |-> FALSE, oldMark |-> FALSE]

Init ==
  /\ now = 0
  /\ expires \in {L + k : k \in Skew}
  /\ rec = 0
  /\ mark = Absent
  /\ end = [x \in Ends |-> [pc |-> "idle", at |-> 0]]
  /\ ended = FALSE
  /\ gc = G0

-----------------------------------------------------------------------------
\* Only skip the marker once even the slowest clock sees the session as expired.

SkipAt == IF Broken = "noSkew" THEN expires ELSE expires + 2*S

EndExpired(x) ==
  /\ end[x].pc = "idle"
  /\ rec # Absent
  /\ \E k \in Skew : now + k >= SkipAt
  /\ ended' = TRUE
  /\ end' = [end EXCEPT ![x].pc = "done"]
  /\ UNCHANGED <<now, expires, rec, mark, gc>>

EndCheck(x) ==
  /\ end[x].pc = "idle"
  /\ rec # Absent
  /\ \E k \in Skew : now + k < SkipAt
  /\ end' = [end EXCEPT ![x] = [pc |-> "sent", at |-> now]]
  /\ UNCHANGED <<now, expires, rec, mark, ended, gc>>

\* The PUT is create-only. When it conflicts, the marker is there already.
EndPut(x) ==
  /\ end[x].pc = "sent"
  /\ now - end[x].at <= F
  /\ mark' = IF mark = Absent THEN now ELSE mark
  /\ ended' = TRUE
  /\ end' = [end EXCEPT ![x].pc = "done"]
  /\ UNCHANGED <<now, expires, rec, gc>>

-----------------------------------------------------------------------------
\* Garbage collection. Each step is one request.

GCClock ==
  /\ gc.pc = "idle"
  /\ \E k \in Skew : gc' = [G0 EXCEPT !.pc = "record", !.clock = now + k]
  /\ UNCHANGED <<now, expires, rec, mark, end, ended>>

\* Without a record, the time in the ULID gives the same expiry.
GCRecord ==
  /\ gc.pc = "record"
  /\ gc' = IF expires < gc.clock \/ Broken = "noExpiry"
           THEN [gc EXCEPT !.pc = "list", !.found = (rec # Absent)]
           ELSE G0
  /\ UNCHANGED <<now, expires, rec, mark, end, ended>>

Old(at) == at # Absent /\ (at < gc.clock - R \/ Broken = "noAge")

GCList ==
  /\ gc.pc = "list"
  /\ gc' = [gc EXCEPT !.pc = "marker", !.oldRec = Old(rec), !.oldMark = Old(mark)]
  /\ UNCHANGED <<now, expires, rec, mark, end, ended>>

GCMarker ==
  /\ gc.pc = "marker"
  /\ mark' = IF gc.oldMark THEN Absent ELSE mark
  /\ gc' = [gc EXCEPT !.pc = "check"]
  /\ UNCHANGED <<now, expires, rec, end, ended>>

GCCheck ==
  /\ gc.pc = "check"
  /\ gc' = IF gc.found /\ gc.oldRec /\ (mark = Absent \/ Broken = "noMarkerCheck")
           THEN [gc EXCEPT !.pc = "delete"]
           ELSE G0
  /\ UNCHANGED <<now, expires, rec, mark, end, ended>>

GCDelete ==
  /\ gc.pc = "delete"
  /\ rec' = Absent
  /\ gc' = G0
  /\ UNCHANGED <<now, expires, mark, end, ended>>

-----------------------------------------------------------------------------

Tick ==
  /\ now < MaxTime
  /\ now' = now + 1
  /\ UNCHANGED <<expires, rec, mark, end, ended, gc>>

Next ==
  \/ \E x \in Ends : EndCheck(x) \/ EndExpired(x) \/ EndPut(x)
  \/ GCClock \/ GCRecord \/ GCList \/ GCMarker \/ GCCheck \/ GCDelete
  \/ Tick

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------

\* After a confirmed logout, the marker stays until the session has expired on
\* every pod's clock. An exchange that then finds no marker can only issue a
\* token that has expired too, because a token never outlives its session.
LoggedOut == ended /\ now - S < expires => mark # Absent

\* A marker always has its record.
MarkerCovered == mark # Absent => rec # Absent
=============================================================================
