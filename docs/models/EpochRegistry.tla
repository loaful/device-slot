---------------------------- MODULE EpochRegistry ----------------------------
(* device-slot v0.9.0 spec §6: epoch registry, delivery gate, Owner Stop, and
   the recoverable lost Commit/Ack (§6.3), as shipped: the reconciliation is
   folded into the Commit itself. The Caller issues epochs (i) and never
   rolls i back; every Commit(e) carries base = e - 1 = the Caller's previous
   i. The Host keeps a floor h (highest epoch committed or burned) and
   accepts Commit(e) on a live carrier only for e > h, setting h = e (an
   epoch the Caller gave up is burned by the next accepted one).
   internal/session/link.go guardCommit is the Host guard; Link.install the
   Caller side.

   One Caller, one Host. The network loses and reorders messages; a cut
   kills the live carrier and the next one is a fresh carrier (the recovery
   ctl). Up to MaxCuts losses, so two successive ambiguous cuts and a cut
   during recovery are covered. Each guard is a constant so a config can
   remove exactly one, and GWindow adds the (i, h) window check the
   implementation removed. *)
EXTENDS Naturals, FiniteSets

CONSTANTS MaxEpoch, MaxCuts,
          GFreeze,       \* Caller freezes old delivery before sending Commit
          GJoin,         \* Host joins old-epoch writers before publishing
          GRecoverySeal, \* Host seals its active data on entering recovery
          GFloor,        \* Host accepts Commit(e) only for e > floor h
          GStopRecheck,  \* Host rechecks Stop under the gate before publish
          GStopJoin,     \* Owner Stop joins every in-flight writer (barrier)
          GWindow        \* (removed) Host also requires h in {e-2, e-1}

VARIABLES
  cI,         \* highest epoch the Caller issued (never rolls back)
  cPhase,     \* active | committing | recovering | stopped
  cPending,   \* epoch of the outstanding Commit (0: none)
  cDeliver,   \* epoch whose payload the Caller delivers (0: none)
  cConn,      \* carrier the Caller treats as live
  acked,      \* epochs whose Ack the Caller received (history only)
  hH,         \* Host floor: highest epoch committed or burned
  hPhase,     \* serving | recovering | stopped
  hServe,     \* epoch the Host admits payload on (0: none)
  hOld,       \* old epoch with an unjoined in-flight writer (0: none)
  hValidated, \* Commit validated under the gate, not yet published (0: none)
  hConn,      \* carrier the Host treats as live
  net,        \* messages in flight
  conn,       \* newest carrier id
  cuts, stop

vars == <<cI, cPhase, cPending, cDeliver, cConn, acked,
          hH, hPhase, hServe, hOld, hValidated, hConn, net, conn, cuts, stop>>
cvars == <<cI, cPhase, cPending, cDeliver, cConn, acked>>
hvars == <<hH, hPhase, hServe, hOld, hValidated, hConn>>

Msg(t, e, c) == [type |-> t, e |-> e, conn |-> c]

Init ==
  \* Epoch 1 is the activation commit; a lost first Ack still aborts the
  \* grant (§6.3), so the model starts with epoch 1 active on carrier 1.
  /\ cI = 1 /\ cPhase = "active" /\ cPending = 0 /\ cDeliver = 1 /\ cConn = 1
  /\ acked = {1}
  /\ hH = 1 /\ hPhase = "serving" /\ hServe = 1 /\ hOld = 0 /\ hValidated = 0
  /\ hConn = 1
  /\ net = {} /\ conn = 1 /\ cuts = 0 /\ stop = FALSE

\* ---- Caller ----------------------------------------------------------------
CallerBeginSwitch ==   \* make-before-break switch: commit i+1 (S3 governor)
  /\ cPhase = "active" /\ ~stop /\ cI < MaxEpoch /\ cConn = conn
  /\ cI' = cI + 1 /\ cPending' = cI + 1 /\ cPhase' = "committing"
  /\ cDeliver' = IF GFreeze THEN 0 ELSE cDeliver
  /\ net' = net \cup {Msg("Commit", cI + 1, cConn)}
  /\ UNCHANGED <<cConn, acked, conn, cuts, stop>> /\ UNCHANGED hvars

CallerResendCommit ==  \* idempotent retransmit on the same carrier
  /\ cPhase = "committing" /\ cConn = conn
  /\ net' = net \cup {Msg("Commit", cPending, cConn)}
  /\ UNCHANGED cvars /\ UNCHANGED hvars /\ UNCHANGED <<conn, cuts, stop>>

CallerRecvAck(m) ==    \* only an identical Ack on the live carrier
  /\ m.type = "Ack" /\ cPhase = "committing" /\ ~stop
  /\ m.e = cPending /\ m.conn = cConn
  /\ cPhase' = "active" /\ cDeliver' = m.e /\ cPending' = 0
  /\ acked' = acked \cup {m.e}
  /\ net' = net \ {m}
  /\ UNCHANGED <<cI, cConn, conn, cuts, stop>> /\ UNCHANGED hvars

CallerDetectLoss ==    \* dead carrier: Recovering, seal own delivery
  /\ cPhase \in {"active", "committing", "recovering"} /\ cConn < conn
  /\ cPhase' = "recovering" /\ cDeliver' = 0 /\ cPending' = 0 /\ cConn' = conn
  /\ UNCHANGED <<cI, acked, net, conn, cuts, stop>> /\ UNCHANGED hvars

CallerRecoverCommit == \* on the recovered ctl: Commit(base = i, e = i + 1)
  /\ cPhase = "recovering" /\ cConn = conn /\ ~stop /\ cI < MaxEpoch
  /\ cI' = cI + 1 /\ cPending' = cI + 1 /\ cPhase' = "committing"
  /\ net' = net \cup {Msg("Commit", cI + 1, cConn)}
  /\ UNCHANGED <<cDeliver, cConn, acked, conn, cuts, stop>> /\ UNCHANGED hvars

CallerLearnsStop ==
  /\ stop /\ cPhase # "stopped"
  /\ cPhase' = "stopped" /\ cDeliver' = 0 /\ cPending' = 0
  /\ UNCHANGED <<cI, cConn, acked, net, conn, cuts, stop>> /\ UNCHANGED hvars

\* ---- Host (follower) -------------------------------------------------------
HostAccepts(e) ==
  /\ GFloor => e > hH
  /\ GWindow => hH \in {e - 2, e - 1}

HostValidate(m) ==     \* gate check: live carrier, no Stop, above the floor
  /\ m.type = "Commit" /\ m.conn = hConn /\ hValidated = 0
  /\ hPhase \in {"serving", "recovering"} /\ ~stop
  /\ HostAccepts(m.e)
  /\ m.e # hServe
  /\ hValidated' = m.e /\ hH' = IF m.e > hH THEN m.e ELSE hH
  /\ net' = net \ {m}
  /\ UNCHANGED <<hPhase, hServe, hOld, hConn>>
  /\ UNCHANGED cvars /\ UNCHANGED <<conn, cuts, stop>>

HostPublish ==         \* seal old admission, join writers, recheck, publish
  /\ hValidated # 0 /\ hPhase # "stopped"
  /\ GStopRecheck => ~stop
  /\ hOld' = IF GJoin THEN 0 ELSE hServe
  /\ hServe' = hValidated /\ hValidated' = 0
  /\ hPhase' = "serving"
  /\ net' = net \cup {Msg("Ack", hValidated, hConn)}
  /\ UNCHANGED <<hH, hConn>> /\ UNCHANGED cvars /\ UNCHANGED <<conn, cuts, stop>>

HostDuplicateCommit(m) == \* an identical Commit replays the identical Ack
  /\ m.type = "Commit" /\ m.conn = hConn /\ m.e = hServe /\ hPhase = "serving"
  /\ net' = (net \ {m}) \cup {Msg("Ack", m.e, hConn)}
  /\ UNCHANGED cvars /\ UNCHANGED hvars /\ UNCHANGED <<conn, cuts, stop>>

HostOldWriterDone ==   \* an unjoined old-epoch writer finishes
  /\ hOld # 0 /\ hOld' = 0
  /\ UNCHANGED <<hH, hPhase, hServe, hValidated, hConn>>
  /\ UNCHANGED cvars /\ UNCHANGED <<net, conn, cuts, stop>>

HostDetectLoss ==      \* dead carrier: Recovering; seal and join active data
  /\ hPhase \in {"serving", "recovering"} /\ hConn < conn
  /\ hPhase' = "recovering" /\ hConn' = conn /\ hValidated' = 0
  /\ hServe' = IF GRecoverySeal THEN 0 ELSE hServe
  /\ hOld' = IF GRecoverySeal THEN 0 ELSE hOld
  /\ UNCHANGED hH /\ UNCHANGED cvars /\ UNCHANGED <<net, conn, cuts, stop>>

OwnerStop ==           \* tombstone, seal, join every writer: the barrier
  /\ ~stop
  /\ stop' = TRUE /\ hPhase' = "stopped" /\ hServe' = 0
  \* without the join, a writer in flight on the served epoch outlives it
  /\ hOld' = IF GStopJoin THEN 0 ELSE hServe
  \* a validated, unpublished Commit dies with the recheck under the gate
  /\ hValidated' = IF GStopRecheck THEN 0 ELSE hValidated
  /\ UNCHANGED <<hH, hConn>> /\ UNCHANGED cvars
  /\ UNCHANGED <<net, conn, cuts>>

HostPublishAfterStop == \* only reachable with the Stop recheck removed
  /\ ~GStopRecheck /\ hValidated # 0 /\ hPhase = "stopped"
  /\ hServe' = hValidated /\ hValidated' = 0
  /\ UNCHANGED <<hH, hPhase, hOld, hConn>> /\ UNCHANGED cvars
  /\ UNCHANGED <<net, conn, cuts, stop>>

\* ---- Environment -----------------------------------------------------------
Drop(m) ==
  /\ net' = net \ {m}
  /\ UNCHANGED cvars /\ UNCHANGED hvars /\ UNCHANGED <<conn, cuts, stop>>

Cut ==                 \* the live carrier (or the recovery ctl) dies
  /\ cuts < MaxCuts /\ ~stop
  /\ cuts' = cuts + 1 /\ conn' = conn + 1
  /\ UNCHANGED cvars /\ UNCHANGED hvars /\ UNCHANGED <<net, stop>>

Done == /\ ((stop /\ cPhase = "stopped") \/ cI = MaxEpoch)
        /\ UNCHANGED cvars /\ UNCHANGED hvars /\ UNCHANGED <<net, conn, cuts, stop>>

\* Named so TLC traces show the action, not "Next".
CallerAck == \E m \in net : CallerRecvAck(m)
HostValidateCommit == \E m \in net : HostValidate(m)
HostReplayAck == \E m \in net : HostDuplicateCommit(m)
Lose == \E m \in net : Drop(m)

Next ==
  \/ CallerBeginSwitch
  \/ CallerResendCommit
  \/ CallerDetectLoss
  \/ CallerRecoverCommit
  \/ CallerLearnsStop
  \/ CallerAck
  \/ HostValidateCommit
  \/ HostReplayAck
  \/ HostPublish
  \/ HostOldWriterDone
  \/ HostDetectLoss
  \/ HostPublishAfterStop
  \/ OwnerStop
  \/ Lose
  \/ Cut
  \/ Done

Spec == Init /\ [][Next]_vars

\* ---- Rules -----------------------------------------------------------------
HostDeliverable == {hServe, hOld} \ {0}
Deliverable == HostDeliverable \cup ({cDeliver} \ {0})

\* No two epochs are ever deliverable at once (§6.3 proof obligation).
SingleDeliverable == Cardinality(Deliverable) <= 1

\* Owner Stop supremacy: after the barrier the Host admits nothing (§10).
StopSupremacy == stop => HostDeliverable = {}

\* Recovery seals and joins active data: nothing is admitted while the Host
\* has no committed live carrier (§6.3, §8).
NoDeliveryWhileRecovering == hPhase = "recovering" => HostDeliverable = {}

\* Both sides deliver the same epoch or one of them delivers nothing.
AgreedEpoch == (cDeliver # 0 /\ hServe # 0) => cDeliver = hServe

\* The floor never passes what the Caller issued.
FloorBelowIssued == hH <= cI

\* Recoverable: while the Caller waits on a Commit over a carrier both sides
\* hold live, the Host either accepts it or already serves it (and replays
\* the Ack). The window check breaks this after two lost Commits.
Recoverable ==
  (cPhase = "committing" /\ cConn = conn /\ hConn = conn /\ ~stop
   /\ hPhase \in {"serving", "recovering"} /\ hValidated = 0)
    => (HostAccepts(cPending) \/ hServe = cPending)

\* Bound the in-flight bag so TLC terminates (retransmits are idempotent).
NetBound == Cardinality(net) <= 3

TypeOK ==
  /\ cI \in 1..MaxEpoch /\ hH \in 0..MaxEpoch
  /\ cPhase \in {"active", "committing", "recovering", "stopped"}
  /\ hPhase \in {"serving", "recovering", "stopped"}

\* Monotone: neither side's floor ever rolls back.
MonotoneStep == [][hH' >= hH /\ cI' >= cI]_vars

\* Reachability witness (violated by the full model, so the trace exists):
\* the codex-02 double ambiguity, Ack(2) lost then Commit(3) lost, then the
\* lease is live again on epoch 4 on both sides.
NotDoubleAmbiguousRecovered ==
  ~(cPhase = "active" /\ 2 \notin acked /\ 3 \notin acked
    /\ cDeliver = 4 /\ hServe = 4)
=============================================================================
