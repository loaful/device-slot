----------------------------- MODULE RecoveryGen -----------------------------
(* device-slot v0.9.0 spec §8 "rgen transition": a side increments rgen only
   after an authenticated RecoveryHello/RecoveryAck reconciled the shared
   floor. The Caller sends RecoveryHello(r) on the pair it found at rgen r; the
   Host answers RecoveryAck(r) and moves to r+1; the Caller moves to r+1 when
   the Ack arrives, and its next message on that ctl (the Commit) confirms the
   Ack to the Host. The carrier may die at any point, so an Ack can be lost any
   number of times in a row. A Host whose last Ack is unconfirmed dials both
   rgen-1 and rgen; otherwise each side dials its own rgen.

   As shipped (internal/session/link.go), RecoveryHello/RecoveryAck are the
   folded recovery Commit/CommitAck on the paired ctl, and the Caller's
   "Commit" that confirms the Ack is the commit_confirm ctl record.

   Rule checked: the two dial sets always intersect, so the rendezvous ladder
   inside one rgen (Rendezvous.tla) always has a shared channel family to pair
   on. Guards are constants so a config can remove one. *)
EXTENDS Naturals

CONSTANTS MaxGen,
          GDialPrev,        \* unconfirmed Host also dials rgen-1
          GConfirmOnCommit  \* Host clears "unconfirmed" only on the Caller's Commit

VARIABLES cR, hR, hUnconf, phase, net

vars == <<cR, hR, hUnconf, phase, net>>

HostDials == IF GDialPrev /\ hUnconf THEN {hR - 1, hR} ELSE {hR}
CallerDials == {cR}

Init == /\ cR = 0 /\ hR = 0 /\ hUnconf = FALSE
        /\ phase = "searching" /\ net = {}

\* Both sides are searching; they pair on any rgen both dial.
Pair(r) ==
  /\ phase = "searching" /\ r \in HostDials \cap CallerDials
  /\ phase' = "paired"
  /\ net' = {[t |-> "Hello", r |-> r]}
  /\ UNCHANGED <<cR, hR, hUnconf>>

HostRecvHello(m) ==
  /\ phase = "paired" /\ m.t = "Hello" /\ m.r + 1 <= MaxGen
  /\ hR' = m.r + 1 /\ hUnconf' = TRUE
  /\ net' = {[t |-> "Ack", r |-> m.r]}
  /\ UNCHANGED <<cR, phase>>

\* With GConfirmOnCommit removed the Host treats its own Ack as confirmed.
HostSelfConfirm ==
  /\ ~GConfirmOnCommit /\ hUnconf
  /\ hUnconf' = FALSE
  /\ UNCHANGED <<cR, hR, phase, net>>

CallerRecvAck(m) ==
  /\ phase = "paired" /\ m.t = "Ack" /\ m.r = cR
  /\ cR' = m.r + 1
  /\ net' = {[t |-> "Commit", r |-> m.r + 1]}
  /\ UNCHANGED <<hR, hUnconf, phase>>

HostRecvCommit(m) ==
  /\ phase = "paired" /\ m.t = "Commit" /\ m.r = hR
  /\ hUnconf' = FALSE /\ phase' = "live" /\ net' = {}
  /\ UNCHANGED <<cR, hR>>

\* The carrier (or the recovery ctl) dies; whatever was in flight is lost.
Cut ==
  /\ phase \in {"paired", "live"}
  /\ phase' = "searching" /\ net' = {}
  /\ UNCHANGED <<cR, hR, hUnconf>>

Done == /\ (cR = MaxGen \/ hR = MaxGen) /\ UNCHANGED vars

Next ==
  \/ \E r \in 0..MaxGen : Pair(r)
  \/ \E m \in net : HostRecvHello(m) \/ CallerRecvAck(m) \/ HostRecvCommit(m)
  \/ HostSelfConfirm \/ Cut \/ Done

Spec == Init /\ [][Next]_vars

\* Consecutive unconfirmed Acks keep the sides within {rgen, rgen+1}.
Within == cR <= hR /\ hR <= cR + 1

\* While searching, the dial sets always share an rgen.
Intersect == phase = "searching" => HostDials \cap CallerDials # {}
=============================================================================
