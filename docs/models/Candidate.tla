------------------------------ MODULE Candidate ------------------------------
(* device-slot v0.9.0 spec §9: the governor's make-before-break candidate,
   prepared while the current carrier serves (internal/session/candidate.go).
   The Caller prepares one candidate carrier against the serving one, and a
   Switch commits it: the Host retires the replaced carrier's work, joins
   it (bounded), and only then acks. A join that does not finish fails the
   Commit. A Cut kills the serving carrier at any time; recovery then
   installs a fresh carrier with only its own work (the sealing and joining
   EpochRegistry.tla checks are taken as given here).

   Guards, each a constant so a config removes exactly one:
     GCandSeal  the candidate admits no payload before its Commit
     GStale     the Caller refuses a candidate prepared against a carrier
                that no longer serves (Link.Switch)
     GJoinLoss  a failed join declares the replaced carrier lost
                (guardCandidate), so the lease recovers *)
EXTENDS Naturals, FiniteSets

CONSTANTS MaxCarrier, GCandSeal, GStale, GJoinLoss

VARIABLES
  serve,    \* carrier the Host serves on (both sides agree outside a Commit)
  phase,    \* serving | recovering
  cand,     \* the Caller's prepared candidate (0: none)
  candBase, \* carrier cand was prepared against
  work,     \* carriers with admitted, unjoined work on the Host
  retired,  \* carriers whose work tracker was ended (reset)
  next      \* next fresh carrier id

vars == <<serve, phase, cand, candBase, work, retired, next>>

Init ==
  /\ serve = 1 /\ phase = "serving" /\ cand = 0 /\ candBase = 0
  /\ work = {1} /\ retired = {} /\ next = 2

Prepare ==            \* the governor starts a candidate trial
  /\ phase = "serving" /\ cand = 0 /\ next <= MaxCarrier
  /\ cand' = next /\ candBase' = serve /\ next' = next + 1
  /\ work' = IF GCandSeal THEN work ELSE work \cup {next}
  /\ UNCHANGED <<serve, phase, retired>>

Drop ==               \* the governor drops the trial (prepare stop)
  /\ cand # 0
  /\ cand' = 0 /\ candBase' = 0 /\ work' = work \ {cand}
  /\ UNCHANGED <<serve, phase, retired, next>>

SwitchJoined ==       \* Commit on cand: retire, join, publish, ack
  /\ cand # 0 /\ phase = "serving"
  /\ GStale => candBase = serve
  /\ serve' = cand /\ cand' = 0 /\ candBase' = 0
  /\ retired' = retired \cup {candBase}
  /\ work' = (work \ {candBase}) \cup {cand}
  /\ UNCHANGED <<phase, next>>

SwitchJoinFails ==    \* the replaced carrier's handler outlives the bound
  /\ cand # 0 /\ phase = "serving"
  /\ GStale => candBase = serve
  /\ retired' = retired \cup {candBase}
  /\ cand' = 0 /\ candBase' = 0 /\ work' = work \ {cand}
  /\ phase' = IF GJoinLoss THEN "recovering" ELSE phase
  /\ UNCHANGED <<serve, next>>

Cut ==                \* the serving carrier dies
  /\ phase = "serving"
  /\ phase' = "recovering"
  /\ UNCHANGED <<serve, cand, candBase, work, retired, next>>

Recover ==            \* a fresh carrier commits the next epoch
  /\ phase = "recovering" /\ next <= MaxCarrier
  /\ serve' = next /\ next' = next + 1 /\ phase' = "serving"
  /\ retired' = retired \cup {serve}
  /\ work' = (work \cap ({cand} \ {0})) \cup {next}
  /\ UNCHANGED <<cand, candBase>>

Done == next > MaxCarrier /\ UNCHANGED vars

Next == Prepare \/ Drop \/ SwitchJoined \/ SwitchJoinFails \/ Cut \/ Recover \/ Done

Spec == Init /\ [][Next]_vars

\* Only the serving carrier has admitted, unjoined work: no two carriers
\* deliver at once (the §6.3 obligation, across a governed switch).
SingleDeliverable == work \subseteq {serve}

\* A carrier whose work was reset never keeps serving: it would refuse
\* every new stream while its liveness looks healthy.
NoZombieServe == phase = "serving" => serve \notin retired

TypeOK == phase \in {"serving", "recovering"} /\ cand \in 0..MaxCarrier
=============================================================================
