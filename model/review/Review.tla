------------------------------- MODULE Review -------------------------------
(***************************************************************************)
(* Garbage collection of the nodes of one repository's review index, and   *)
(* the races of a merge with its cancellation, with the reports of a       *)
(* required check, and with approvals, withdrawals and changes to the      *)
(* number of approvals. It also has the review marker and through_seq      *)
(* after a restore. The rules are in                                       *)
(* docs/adr/0094-review-node-retention.md,                                 *)
(* docs/adr/0086-approval-attestations.md,                                 *)
(* docs/adr/0087-review-storage.md, docs/adr/0093-ref-policy.md and        *)
(* docs/adr/0098-required-status-checks.md. Margit.tla models the commit   *)
(* protocol, so a commit here has only the steps that decide what a        *)
(* manifest names and when.                                                *)
(***************************************************************************)
EXTENDS Integers, Sequences, FiniteSets, TLC

CONSTANTS
  Commits,    \* commits, each of which changes the index if there is one
  Enables,    \* the commits that turn review on. Without any, it starts on
  GCs,
  Merges,     \* requests to merge one version, all with the same operation ID
  Cancels,    \* requests to cancel that merge
  Successes,  \* requests to report the success of an older CI run, all with one ID
  Pendings,   \* requests to report the pending of a newer CI run, all with one ID
  MaxRebase,  \* retries of a commit or a request on a newer manifest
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
  man,        \* the manifest: the commit that wrote it, the nodes of its tree, the
              \* two branches of the version, the receipt of the merge or its
              \* cancellation, the log of the entries of both, the current check
              \* results, the ref policy, each reviewer's latest decision, and the
              \* entries of all reports, approvals and withdrawals
  net,        \* the manifest CASes that the store may still apply
  commit,
  req,        \* the merge, cancel, report, approval, withdrawal and policy requests
  obs,        \* the observations in the bucket
  rec,        \* GC run -> the observation it is about to write
  gc,         \* GC run -> its pass over the nodes
  named,      \* node -> when the last manifest that names it was replaced, for B
  viol,       \* names of violated step properties
  epoch       \* a repository of its own, for restores

vars == <<now, obj, man, net, commit, req, obs, rec, gc, named, viol, epoch>>

\* The people who can approve, their requests to approve, requests to withdraw an approval
\* and writes of the ref policy. Each request has its own ID. These are definitions, so
\* only a configuration that has any needs to set them.
Reviewers == {}
Approvals == {}
Withdrawals == {}
Policies == {}

\* The requests around a restore, and how many restores there can be. An operation is a
\* registration, an approval, a withdrawal, a merge, a cancellation or a check report.
Pushes == {}
Settings == {}
Starts == {}      \* runs of review enable
Operations == {}
MaxRestores == 0

\* A tree is a root and one leaf. A commit always replaces the root, and keeps
\* the leaf unless its records are in it. Every upload has a fresh key.
Node(x, try, part) == <<x, try, part>>

NoReview == {}
FirstTree == {Node("init", 0, "root"), Node("init", 0, "leaf")}

\* The first nodes are old enough to delete as soon as they are unreferenced.
FirstUpload == 0 - 2 * R - 1

\* moved says that the index has a ref record later than the version.
FirstRefs == [source |-> [at |-> "head", moved |-> FALSE],
              target |-> [at |-> "base", moved |-> FALSE]]
NoReceipt == <<>>

\* The check that the target requires, as a commit and a reporter. Without reports, no
\* rule requires one.
Reports == Successes \cup Pendings
Required == <<FirstRefs.source.at, "ci">>

\* An entry stands for its seq, because each seq has one entry.
FirstEntry == <<"init", 0>>
NoEntry == <<>>

\* The older run has reported pending. The reviewed head has a success from another
\* reporter, and another commit has one from the right reporter.
FirstChecks ==
  IF Reports = {} THEN <<>>
  ELSE (Required :> [by |-> FirstEntry, state |-> "pending"])
       @@ (<<Required[1], "other">> :> [by |-> FirstEntry, state |-> "success"])
       @@ (<<"other", Required[2]>> :> [by |-> FirstEntry, state |-> "success"])

Decisions == Approvals \cup Withdrawals
Nobody == "none"

\* approved says that the index has the reviewer's approval, and withdrawn that their
\* latest withdrawal is later. A withdrawal leaves the approval in the index.
FirstDecisions ==
  [r \in Reviewers |-> [approved |-> FALSE, withdrawn |-> FALSE, withdrawal |-> NoEntry]]

\* The entry stands for the revision, because every policy write has a fresh one.
FirstPolicy == [by |-> FirstEntry, approvals |-> IF Reviewers = {} THEN 0 ELSE 1]

\* The kinds of markers. Only an initial- marker is ever in a manifest. A restored- marker
\* is always new, and nothing compares two of them, so one value stands for all.
NoMarker == "none"
Initial == "initial"
Restored == "restored"

\* The manifest of the restore part has only its last commit, seq and review state, which
\* is a marker and through_seq. held has the markers that running pods read at startup.
\* enabled says whether the last restore brought back a manifest with review enabled, and
\* back that somebody put the initial- marker back after it.
FirstEpoch ==
  LET m == [by |-> "init", seq |-> 1, marker |-> NoMarker, through |-> 0]
  IN [man |-> m, past |-> {m}, net |-> {}, held |-> {Initial}, restores |-> 0,
      enabled |-> FALSE, back |-> FALSE,
      req |-> [x \in Pushes \cup Settings \cup Starts \cup Operations |->
                 [pc |-> "idle", tries |-> 0]]]

M0 == [by |-> <<"init", 0>>, tree |-> {}, refs |-> FirstRefs, receipt |-> NoReceipt, log |-> <<>>,
       checks |-> FirstChecks, policy |-> FirstPolicy, decisions |-> FirstDecisions, reported |-> {}]

NoObs == [at |-> 0, time |-> 0, tree |-> {}]
C0 == [pc |-> "idle", snap |-> M0, start |-> -1, rebases |-> 0,
       tree |-> {}]
Q0 == [pc |-> "idle", snap |-> M0, tries |-> 0, res |-> <<"none">>, after |-> NoEntry,
       reviewer |-> Nobody]
G0 == [pc |-> "idle", seen |-> NoObs, tree |-> {}, limit |-> 0, del |-> {}]

Init ==
  /\ now = 0
  /\ man = [M0 EXCEPT !.tree = IF Enables = {} THEN FirstTree ELSE NoReview]
  /\ obj = [k \in man.tree |-> FirstUpload]
  /\ net = {} /\ obs = {} /\ viol = {}
  /\ commit = [x \in Commits |-> C0]
  /\ req = [x \in Merges \cup Cancels \cup Reports \cup Decisions \cup Policies |->
              IF x \in Successes THEN [Q0 EXCEPT !.after = FirstEntry] ELSE Q0]
  /\ rec = [x \in GCs |-> NoObs]
  /\ gc = [x \in GCs |-> G0]
  /\ named = [k \in {} |-> 0]
  /\ epoch = FirstEpoch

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

\* The branches after a push, which moves one of them or some other branch. It never
\* moves a branch to where it already is, so away and back takes two pushes. Without
\* a merge, no property depends on them.
Pushed(refs) ==
  IF Merges = {} THEN {refs}
  ELSE {refs} \cup UNION {{[refs EXCEPT ![b] = [at |-> c, moved |-> TRUE]] :
                             c \in {"head", "base", "other"} \ {refs[b].at}} :
                            b \in {"source", "target"}}

\* No manifest comes back, so a CAS on a replaced one can never apply.
CommitSend(x) ==
  /\ commit[x].pc = "send"
  /\ now - commit[x].start <= D \/ Broken = "noCommitBound"
  /\ \E refs \in Pushed(commit[x].snap.refs) :
       net' = IF man # commit[x].snap THEN net
              ELSE net \cup {[from |-> x, at |-> now,
                              next |-> [commit[x].snap EXCEPT !.by = <<x, commit[x].rebases>>,
                                          !.tree = commit[x].tree, !.refs = refs]]}
  /\ commit' = [commit EXCEPT ![x].pc = "wait"]
  /\ UNCHANGED <<now, obj, man, obs, rec, gc, named, viol>>

\* The branches that the CAS of a request has to leave. A merge moves the target to the
\* reviewed head and nothing else, and a cancellation moves nothing.
RefsAfter(x) ==
  IF x \in Merges
  THEN [man.refs EXCEPT !.target = [at |-> FirstRefs.source.at, moved |-> TRUE]]
  ELSE man.refs

\* The reviewers whose approval counts.
Approvers == {r \in Reviewers : man.decisions[r].approved /\ ~man.decisions[r].withdrawn}

\* Every CAS in net expects the current manifest, so the others fail.
Apply(r) ==
  /\ man' = r.next
  /\ net' = {}
  /\ named' = [k \in DOMAIN named \cup (man.tree \ r.next.tree) |->
                 IF k \in man.tree THEN now ELSE named[k]]
  /\ commit' = IF r.from \in Commits THEN [commit EXCEPT ![r.from] = [C0 EXCEPT !.pc = "done"]]
               ELSE commit
  /\ viol' = viol
       \cup (IF r.from \in Merges /\ man.refs # FirstRefs THEN {"stale"} ELSE {})
       \cup (IF r.from \in Merges \cup Cancels /\ r.next.refs # RefsAfter(r.from)
             THEN {"refs"} ELSE {})
       \cup (IF r.from \in Merges /\ Reports # {} /\ man.checks[Required].state # "success"
             THEN {"check"} ELSE {})
       \cup (IF r.from \in Reports /\ man.checks[Required].by # r.after
             THEN {"after"} ELSE {})
       \cup (IF r.from \in Merges /\ Cardinality(Approvers) < man.policy.approvals
             THEN {"approval"} ELSE {})
       \cup (IF /\ r.from \in Approvals
                /\ \/ man.refs # FirstRefs
                   \/ man.decisions[r.reviewer].withdrawal # r.after
             THEN {"decision"} ELSE {})
  /\ UNCHANGED <<now, obj, obs, rec, gc>>

-----------------------------------------------------------------------------
\* Merges and cancellations, Spec 5 section 3.6 and ADR 0087. A retry by the forge
\* is another request. Its receipt has the same key, whichever kind it is. No
\* configuration has GC and requests, so a request leaves the tree as it is.

SetReq(x, record) == req' = [req EXCEPT ![x] = record]

Outcome(x) == IF x \in Merges THEN "merged" ELSE "cancelled"
ReqEntry(x) == <<Outcome(x), x, req[x].tries>>

\* What the forge concludes from a request that gave it no receipt. The broken rule
\* takes a missing receipt as proof that the merge never commits. That is wrong only
\* if a CAS lands later, and with one merge request that has to be its own.
NoAnswer(x) ==
  IF Broken = "noAnswerEnds" /\ x \in Merges /\ man.log = <<>> THEN <<"refused">>
  ELSE <<"none">>

Mergeable(refs) ==
  \A b \in (IF Broken = "targetOnly" THEN {"target"} ELSE {"source", "target"}) :
    /\ refs[b].at = FirstRefs[b].at
    /\ ~refs[b].moved \/ Broken = "tipsOnly"

\* The exact commit and reporter need a success. What another pair has doesn't count.
Checked(checks) ==
  \/ Reports = {}
  \/ \E k \in DOMAIN checks :
       /\ checks[k].state = "success"
       /\ k[1] = Required[1] \/ Broken = "anyCommit"
       /\ k[2] = Required[2] \/ Broken = "anyReporter"

\* The branch has as many approvals as its rule requires. A push may keep its answer
\* while the policy has the same revision, but a merge that does so misses a withdrawal.
Approved(x) ==
  LET again == req[x].pc = "wait"
      counted == IF Broken = "withdrawnCounts" THEN {r \in Reviewers : man.decisions[r].approved}
                 ELSE Approvers
      policy == IF again /\ Broken = "oldPolicy" THEN req[x].snap.policy ELSE man.policy
  IN \/ Cardinality(counted) >= policy.approvals
     \/ again /\ Broken = "samePolicy" /\ man.policy = req[x].snap.policy

\* The receipt that a request finds, whole, so the forge learns which entry committed.
Found(x) ==
  IF Broken = "ownReceipt" THEN <<man.receipt[1], x, req[x].tries>> ELSE man.receipt

SkipsLookup(x) ==
  \/ Broken = "noLookup"
  \/ Broken = "noCancelReplay" /\ x \in Cancels /\ man.receipt[1] = "cancelled"

\* Reads the manifest and decides on it. A request whose CAS lost starts over on the
\* newer manifest, unless that has its own entry. The order of the checks matters. A
\* receipt comes before the branches, because the merge itself moved the target, and
\* before the required check and the approvals, because a newer run can report and a
\* reviewer can withdraw after the merge. A merge without a success or an approval isn't
\* refused for good, so it has another result than a stale one.
ReqRead(x) ==
  /\ \/ req[x].pc = "idle"
     \/ req[x].pc = "wait" /\ man # req[x].snap
  /\ LET again == req[x].pc = "wait"
         stale == x \in Merges /\ ~Mergeable(man.refs)
         unchecked == /\ x \in Merges
                      /\ \/ ~Checked(man.checks) /\ ~(again /\ Broken = "noCheckRecheck")
                         \/ ~Approved(x)
         Done(res) == SetReq(x, [Q0 EXCEPT !.pc = "done", !.res = res])
         Commit == SetReq(x, [req[x] EXCEPT !.pc = "send", !.snap = man,
                                           !.tries = IF again THEN @ + 1 ELSE @])
     IN IF again /\ \E i \in 1..Len(man.log) : man.log[i] = ReqEntry(x)
        THEN Done(ReqEntry(x))
        ELSE IF again /\ req[x].tries = MaxRebase THEN Done(NoAnswer(x))
        ELSE IF again /\ Broken = "noRecheck" THEN Commit
        ELSE IF stale /\ Broken = "refsFirst" THEN Done(<<"refused">>)
        ELSE IF unchecked /\ Broken = "checkFirst" THEN Done(<<"unchecked">>)
        ELSE IF man.receipt # NoReceipt /\ ~SkipsLookup(x) THEN Done(Found(x))
        ELSE IF stale THEN Done(<<"refused">>)
        ELSE IF unchecked THEN Done(<<"unchecked">>)
        ELSE Commit
  /\ viol' = viol \cup (IF /\ req'[x].res \in {<<"refused">>, <<"unchecked">>}
                           /\ man.log # <<>>
                        THEN {"replay"} ELSE {})
  /\ UNCHANGED <<now, obj, man, net, commit, obs, rec, gc, named>>

\* The branches that a request writes. RefsAfter says what they have to be.
ReqRefs(x, refs) ==
  LET merged == [refs EXCEPT !.target = [at |-> "head", moved |-> TRUE]]
  IN IF x \in Merges
     THEN IF Broken = "noTargetMove" THEN refs
          ELSE IF Broken = "sourceMoves"
          THEN [merged EXCEPT !.source = [at |-> "base", moved |-> TRUE]]
          ELSE merged
     ELSE IF Broken = "cancelMoves" THEN merged ELSE refs

\* One CAS moves the target, if this is a merge, and writes the entry and the receipt.
ReqSend(x) ==
  /\ req[x].pc = "send"
  /\ LET s == req[x].snap
         next == [s EXCEPT !.by = <<x, req[x].tries>>,
                    !.refs = ReqRefs(x, @),
                    !.receipt = IF Broken = "noReceipt" THEN @ ELSE ReqEntry(x),
                    !.log = Append(@, ReqEntry(x))]
     IN net' = IF man # s THEN net ELSE net \cup {[from |-> x, at |-> now, next |-> next]}
  /\ SetReq(x, [req[x] EXCEPT !.pc = "wait"])
  /\ UNCHANGED <<now, obj, man, commit, obs, rec, gc, named, viol>>

\* The forge gets no receipt, because the pod died, the reply was lost, the outcome
\* stayed unknown or storage refused the request for its size. The CAS stays in net.
ReqEnd(x) ==
  /\ req[x].pc \in {"send", "wait"}
  /\ SetReq(x, [Q0 EXCEPT !.pc = "done", !.res = NoAnswer(x)])
  /\ UNCHANGED <<now, obj, man, net, commit, obs, rec, gc, named, viol>>

-----------------------------------------------------------------------------
\* Reports of the required check, Spec 5 section 3.9 and ADR 0098. A resend after a lost
\* reply is another request with the same ID and after. ReqEnd ends a report too.

\* The newer run reads the seq of the current result before it starts. All requests for
\* its pending name that seq in after, whatever commits meanwhile.
RunStart ==
  /\ Pendings # {} /\ \A x \in Pendings : req[x] = Q0
  /\ req' = [x \in DOMAIN req |->
               IF x \in Pendings THEN [Q0 EXCEPT !.after = man.checks[Required].by] ELSE req[x]]
  /\ UNCHANGED <<now, obj, man, net, commit, obs, rec, gc, named, viol>>

\* The entry has the ID of the report that x sends.
SameReport(x, entry) ==
  \/ x \in Successes /\ entry[1] \in Successes
  \/ x \in Pendings /\ entry[1] \in Pendings

SkipsAfter(x) ==
  \/ Broken = "noAfter"
  \/ Broken = "stalePending" /\ x \in Pendings

ReportEntry(x) == <<x, req[x].tries>>

\* Reads the manifest and decides on it. A report whose CAS lost starts over, unless the
\* newer manifest has its own entry, which a later report can have replaced already.
ReportRead(x) ==
  /\ req[x].after # NoEntry
  /\ \/ req[x].pc = "idle"
     \/ req[x].pc = "wait" /\ man # req[x].snap
  /\ LET again == req[x].pc = "wait"
         current == man.checks[Required]
         same == SameReport(x, current.by)
         Done(res) == SetReq(x, [Q0 EXCEPT !.pc = "done", !.res = res])
     IN /\ IF again /\ ReportEntry(x) \in man.reported
           THEN Done(<<"reported", IF Broken = "currentReport" THEN current.by ELSE ReportEntry(x)>>)
           ELSE IF again /\ req[x].tries = MaxRebase THEN Done(<<"none">>)
           ELSE IF same /\ Broken # "noReportReplay"
           THEN Done(<<"reported", IF Broken = "ownReport" THEN ReportEntry(x) ELSE current.by>>)
           ELSE IF current.by # req[x].after /\ ~SkipsAfter(x) THEN Done(<<"conflict">>)
           ELSE SetReq(x, [req[x] EXCEPT !.pc = "send", !.snap = man,
                                         !.tries = IF again THEN @ + 1 ELSE @])
        /\ viol' = viol \cup (IF same /\ req'[x].res = <<"conflict">> THEN {"replay"} ELSE {})
  /\ UNCHANGED <<now, obj, man, net, commit, obs, rec, gc, named>>

\* One CAS writes the entry and makes the report the current result. It carries after for
\* the check in Apply, because the request can end before the store applies the CAS.
ReportSend(x) ==
  /\ req[x].pc = "send"
  /\ LET s == req[x].snap
         result == [by |-> ReportEntry(x),
                    state |-> IF x \in Successes THEN "success" ELSE "pending"]
         next == [s EXCEPT !.by = ReportEntry(x), !.checks = [@ EXCEPT ![Required] = result],
                           !.reported = @ \cup {ReportEntry(x)}]
     IN net' = IF man # s THEN net
               ELSE net \cup {[from |-> x, at |-> now, next |-> next, after |-> req[x].after]}
  /\ SetReq(x, [req[x] EXCEPT !.pc = "wait"])
  /\ UNCHANGED <<now, obj, man, commit, obs, rec, gc, named, viol>>

-----------------------------------------------------------------------------
\* Approvals, withdrawals and the ref policy, Spec 5 section 3.5 and ADRs 0086 and 0093.
\* ReqEnd ends an approval or a withdrawal too. No property depends on the answer that
\* its client gets.

\* A reviewer opens the page, which shows their latest withdrawal, and the approval names
\* it. The request can arrive much later.
ApprovalStart(x) ==
  /\ req[x] = Q0
  /\ \E r \in Reviewers :
       SetReq(x, [Q0 EXCEPT !.reviewer = r, !.after = man.decisions[r].withdrawal])
  /\ UNCHANGED <<now, obj, man, net, commit, obs, rec, gc, named, viol>>

\* An approval needs a version that isn't stale and has to name the latest withdrawal.
Approvable(x) ==
  \/ req[x].pc = "wait" /\ Broken = "noDecisionRecheck"
  \/ /\ man.refs = FirstRefs \/ Broken = "staleApproval"
     /\ \/ man.decisions[req[x].reviewer].withdrawal = req[x].after
        \/ Broken = "anyWithdrawal"
        \/ Broken = "olderWithdrawal" /\ req[x].after # NoEntry

\* Reads the manifest and decides on it. A withdrawal can be of anyone's approval and is
\* never refused. A request whose CAS lost starts over, unless the newer manifest has its
\* own entry.
DecisionRead(x) ==
  /\ x \in Approvals => req[x].reviewer # Nobody
  /\ \/ req[x].pc = "idle"
     \/ req[x].pc = "wait" /\ man # req[x].snap
  /\ LET again == req[x].pc = "wait"
     IN IF \/ again /\ (ReportEntry(x) \in man.reported \/ req[x].tries = MaxRebase)
           \/ x \in Approvals /\ ~Approvable(x)
        THEN SetReq(x, [Q0 EXCEPT !.pc = "done"])
        ELSE \E r \in IF req[x].reviewer = Nobody THEN Reviewers ELSE {req[x].reviewer} :
               SetReq(x, [req[x] EXCEPT !.pc = "send", !.snap = man, !.reviewer = r,
                                        !.tries = IF again THEN @ + 1 ELSE @])
  /\ UNCHANGED <<now, obj, man, net, commit, obs, rec, gc, named, viol>>

\* One CAS writes the entry and the decision. It carries the reviewer and after for the
\* check in Apply.
DecisionSend(x) ==
  /\ req[x].pc = "send"
  /\ LET s == req[x].snap
         r == req[x].reviewer
         decision == IF x \in Approvals
                     THEN [s.decisions[r] EXCEPT !.approved = TRUE, !.withdrawn = FALSE]
                     ELSE [s.decisions[r] EXCEPT !.withdrawn = TRUE, !.withdrawal = ReportEntry(x)]
         next == [s EXCEPT !.by = ReportEntry(x), !.decisions[r] = decision,
                           !.reported = @ \cup {ReportEntry(x)}]
     IN net' = IF man # s THEN net
               ELSE net \cup {[from |-> x, at |-> now, next |-> next,
                               reviewer |-> r, after |-> req[x].after]}
  /\ SetReq(x, [req[x] EXCEPT !.pc = "wait"])
  /\ UNCHANGED <<now, obj, man, commit, obs, rec, gc, named, viol>>

\* An admin changes the number of approvals between 1 and 2. A policy write that loses
\* its CAS ends in a conflict, so it has one attempt. Its read and its send are one step,
\* because a CAS on a manifest that was replaced between them does nothing.
PolicySet(x) ==
  /\ req[x].pc = "idle"
  /\ net' = net \cup {[from |-> x, at |-> now,
                       next |-> [man EXCEPT !.by = <<x, 0>>,
                                   !.policy = [by |-> <<x, 0>>, approvals |-> 3 - @.approvals]]]}
  /\ SetReq(x, [Q0 EXCEPT !.pc = "done"])
  /\ UNCHANGED <<now, obj, man, commit, obs, rec, gc, named, viol>>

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
\* A restore, ADR 0087 and Spec 4 section 3.5.6. This part shares only viol with the
\* others, and no configuration has both.

Gap(m) == m.marker # NoMarker /\ m.through # m.seq

SkipsGap(x) ==
  \/ Broken = "pushClosesGap" /\ x \in Pushes
  \/ Broken = "settingClosesGap" /\ x \in Settings
  \/ Broken = "operationSkipsGap" /\ x \in Operations

\* Whether a pod that holds a marker commits the request on the current manifest. Every
\* operation names the initial- marker, also one that was sent before a restore.
Accepts(x, marker) ==
  LET m == epoch.man
  IN CASE x \in Starts -> /\ m.marker = NoMarker
                          /\ marker = Initial \/ Broken = "enableRestored"
       [] x \in Operations -> /\ m.marker = Initial
                              /\ marker = m.marker \/ Broken = "noPodMarker"
                              /\ ~Gap(m) \/ SkipsGap(x)
       [] OTHER -> marker # Restored \/ Broken # "restoredStopsWrites"

\* The manifest that the request writes. A commit that may not raise through_seq leaves
\* the review state as it is.
Written(x, marker) ==
  LET m == epoch.man
      raises == /\ m.marker # NoMarker
                /\ ~Gap(m) \/ SkipsGap(x)
                /\ marker # Restored \/ Broken = "restoredRaises"
  IN [by |-> x, seq |-> m.seq + 1,
      marker |-> IF x \in Starts THEN marker ELSE m.marker,
      through |-> IF x \in Starts \/ raises THEN m.seq + 1 ELSE m.through]

\* A pod reads the manifest, decides and sends its CAS. That is one step, as in PolicySet.
\* A request whose CAS lost starts over on any pod, but an enable never does.
EpochSend(x) ==
  /\ LET q == epoch.req[x]
         again == q.pc = "wait"
     IN /\ \/ q.pc = "idle"
           \/ /\ again /\ x \notin Starts /\ q.tries < MaxRebase
              /\ \A r \in epoch.net : r.from # x
        /\ \E marker \in epoch.held :
             epoch' = IF Accepts(x, marker)
                      THEN [epoch EXCEPT !.net = @ \cup {[from |-> x, next |-> Written(x, marker)]},
                                         !.req[x] = [pc |-> "wait",
                                                     tries |-> IF again THEN @.tries + 1 ELSE 0]]
                      ELSE [epoch EXCEPT !.req[x].pc = "refused"]
  /\ UNCHANGED viol

\* Every CAS in net expects the current manifest, as in Apply.
EpochApply(r) ==
  LET m == epoch.man
      reviews == r.from \in Starts \cup Operations
      changes == reviews \/ r.next.marker # m.marker \/ r.next.through # m.through
      after == epoch.restores > 0
      enabledBefore == \E p \in epoch.past : p.marker # NoMarker
  IN /\ epoch' = [epoch EXCEPT !.man = r.next, !.past = @ \cup {r.next}, !.net = {},
                               !.req[r.from].pc = "done"]
     /\ viol' = viol
          \cup (IF changes /\ after /\ ~epoch.back THEN {"restored"} ELSE {})
          \cup (IF r.from \in Operations /\ epoch.req[r.from].pc = "ended" THEN {"late"} ELSE {})
          \cup (IF changes /\ Gap(m) THEN {"gap"} ELSE {})
          \cup (IF r.from \in Operations /\ epoch.back /\ epoch.enabled THEN {"reopened"} ELSE {})
          \cup (IF r.from \in Starts /\ epoch.back /\ enabledBefore THEN {"reenabled"} ELSE {})

\* The steps of a restore are one step here, because no pod runs between them. Every pod
\* has stopped, which ends the requests they were handling, and the provider has confirmed
\* that no CAS can still land. One that did land is an EpochApply before this step. A
\* request that no pod has read yet can still arrive afterwards. Any manifest so far can
\* come back. In an enabled repository, the current one also stands for a restore of only
\* the forge database, and without the drain it still takes a CAS that was sent before.
Restore ==
  /\ epoch.restores < MaxRestores
  /\ \E m \in epoch.past :
       epoch' = [epoch EXCEPT !.man = m, !.restores = @ + 1,
                   !.enabled = m.marker # NoMarker, !.back = FALSE,
                   !.net = IF Broken = "noDrain" /\ m = epoch.man THEN @ ELSE {},
                   !.held = IF Broken = "sameMarker" THEN @ ELSE {Restored},
                   !.req = [x \in DOMAIN @ |-> IF @[x].pc = "wait" THEN [@[x] EXCEPT !.pc = "ended"]
                                               ELSE @[x]]]
  /\ UNCHANGED viol

\* Somebody puts the initial- marker back, which ADR 0087 forbids. Pods restart one at a
\* time, so some can hold either marker from then on.
MarkerBack ==
  /\ epoch.restores > 0 /\ ~epoch.back
  /\ epoch' = [epoch EXCEPT !.held = @ \cup {Initial}, !.back = TRUE]
  /\ UNCHANGED viol

EpochNext ==
  /\ \/ \E x \in DOMAIN epoch.req : EpochSend(x)
     \/ \E r \in epoch.net : EpochApply(r)
     \/ Restore
     \/ MarkerBack
  /\ UNCHANGED <<now, obj, man, net, commit, req, obs, rec, gc, named>>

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

ReviewNext ==
  \/ /\ \/ \E x \in Commits : CommitRead(x) \/ CommitUpload(x) \/ CommitSend(x)
        \/ \E r \in net : Apply(r)
        \/ \E x \in GCs : \/ Observe(x) \/ ObservePut(x) \/ GCRead(x) \/ GCList(x)
                          \/ GCDelete(x) \/ GCForget(x) \/ GCEnd(x)
        \/ Tick
        \/ Forge
     /\ UNCHANGED req
  \/ \E x \in Merges \cup Cancels : ReqRead(x) \/ ReqSend(x) \/ ReqEnd(x)
  \/ \E x \in Reports : ReportRead(x) \/ ReportSend(x) \/ ReqEnd(x)
  \/ RunStart
  \/ \E x \in Approvals : ApprovalStart(x)
  \/ \E x \in Decisions : DecisionRead(x) \/ DecisionSend(x) \/ ReqEnd(x)
  \/ \E x \in Policies : PolicySet(x)

Next == (ReviewNext /\ UNCHANGED epoch) \/ EpochNext

Spec == Init /\ [][Next]_vars

\* GC runs are interchangeable, so TLC visits only one order of them.
AnyGC == Permutations(GCs)

\* The same goes for reviewers and for the requests of one kind.
AnyDecision == Permutations(Reviewers) \cup Permutations(Merges) \cup Permutations(Approvals)
               \cup Permutations(Policies)

\* And for the requests around a restore.
AnyWrite == Permutations(Pushes) \cup Permutations(Operations)

-----------------------------------------------------------------------------

\* Every node that the manifest names exists.
LiveExists == man.tree \subseteq DOMAIN obj

\* A backup that takes at most B finds every node its manifest names.
BackupKept == "backup" \notin viol

\* GC retains every node after its upload, also one that no manifest ever named.
UploadKept == "young" \notin viol

\* The merge commits or is cancelled, once, and the receipt is that of its entry.
OneOutcome == Len(man.log) <= 1
ReceiptMatches == man.receipt = IF man.log = <<>> THEN NoReceipt ELSE man.log[Len(man.log)]

\* Every receipt that the forge got names the entry that committed, from then on, also
\* after a late CAS.
AnswerKept ==
  \A x \in DOMAIN req : req[x].res[1] \in {"merged", "cancelled"} =>
    /\ man.log # <<>>
    /\ \A i \in 1..Len(man.log) : man.log[i] = req[x].res

\* A merge that is refused because a branch moved has not committed and never will.
RefusalKept ==
  (\E x \in DOMAIN req : req[x].res = <<"refused">>) =>
    \A i \in 1..Len(man.log) : man.log[i][1] # "merged"

\* A merge commits only if neither branch has moved since the version, not even away
\* and back.
MergeCurrent == "stale" \notin viol

\* The CAS that commits a merge moves the target to the reviewed head and leaves the
\* source, and the one that commits a cancellation leaves both.
RefsAtomic == "refs" \notin viol

\* A merge commits only on a manifest in which the reviewed head has a success from the
\* required reporter.
MergeChecked == "check" \notin viol

\* A merge commits only on a manifest that has as many approvals that count as its own
\* policy requires.
MergeApproved == "approval" \notin viol

\* An approval commits only on a manifest in which the version isn't stale and the
\* reviewer's latest withdrawal is the one that the approval names.
ApprovalOrdered == "decision" \notin viol

\* Once the newer run has reported pending, the older run's success is never current.
NewerRunKept ==
  (\E e \in man.reported : e[1] \in Pendings) => man.checks[Required].by[1] \in Pendings

\* A report commits only on a manifest whose current result is the one that its after names.
ReportOrdered == "after" \notin viol

\* Every seq that a reporter got is that of a committed report with the ID it sent. The
\* run's next report names it in after.
ReportKept ==
  \A x \in Reports : req[x].res[1] = "reported" =>
    /\ req[x].res[2] \in man.reported
    /\ SameReport(x, req[x].res[2])

\* No merge is refused once the merge has a receipt, and no report while it is the
\* current result.
ReplayAnswered == "replay" \notin viol

\* From a restore until somebody puts the initial- marker back, no enable or operation
\* commits, and no other commit changes the review state.
RestoreEndsReview == "restored" \notin viol

\* No operation whose CAS was sent before a restore commits after it.
NoLateOperation == "late" \notin viol

\* On a manifest with a gap, the same holds whatever marker the pod holds.
GapKept == "gap" \notin viol

\* No push or settings change is refused because of a restored- marker or a gap.
WritesAccepted == \A x \in Pushes \cup Settings : epoch.req[x].pc # "refused"

\* Not properties of the protocol. broken.txt expects all four to fail. The first two show
\* that a push and a settings change commit after a restore, because nothing else leaves a
\* gap. The others show what a marker put back too early allows. An operation commits if
\* the restored manifest had review enabled and there is no gap yet. A second enable
\* commits after a rollback to before the first.
NoPushAfterRestore == ~(Gap(epoch.man) /\ epoch.man.by \in Pushes)
NoSettingAfterRestore == ~(Gap(epoch.man) /\ epoch.man.by \in Settings)
StaysClosed == "reopened" \notin viol
StaysDisabled == "reenabled" \notin viol

\* Not properties of the protocol. broken.txt expects both to fail, which shows that
\* a merge and a cancellation can commit.
NeverMerged == man.receipt = NoReceipt \/ man.receipt[1] # "merged"
NeverCancelled == man.receipt = NoReceipt \/ man.receipt[1] # "cancelled"

\* Not properties of the protocol. broken.txt expects both to fail, which shows that
\* GC deletes a replaced node and a node of an abandoned enable. Only GCDelete removes
\* a node from obj. The first tree is there from the start if review is on, and an
\* enable uploads its root and leaf together.
KeepsReplaced == FirstTree \subseteq DOMAIN obj
KeepsAbandoned ==
  \A k \in DOMAIN obj : Abandoned(k) =>
    {Node(k[1], k[2], "root"), Node(k[1], k[2], "leaf")} \subseteq DOMAIN obj
=============================================================================
