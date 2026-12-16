------------------------------ MODULE JoinLost ------------------------------
(* device-slot v0.9.0 spec §11 (internal/session/link.go joinLost): before
   the Host acks a Commit it joins the work of every carrier retired so far.
   A governed switch and a recovery may join at once (codex S3-1: the two
   joiners shared one lost-work list, and the first to finish cleared it,
   so the second's iteration panicked and work retired after the first
   joiner's snapshot was never joined).

   Guard, a constant so a config removes it:
     GIdentity  a joiner removes from the lost list exactly the works it
                joined (by identity), never the whole list *)
EXTENDS Naturals, FiniteSets

CONSTANTS Carriers, Joiners, GIdentity

VARIABLES
  lost,     \* retired carriers whose work no joiner has finished joining
  retired,  \* carriers retired so far
  snap,     \* the works each joiner is joining
  active,   \* joiners in progress
  dropped   \* works removed from lost without any joiner joining them

vars == <<lost, retired, snap, active, dropped>>

Init ==
  /\ lost = {} /\ retired = {} /\ snap = [j \in Joiners |-> {}]
  /\ active = {} /\ dropped = {}

Retire(c) ==          \* a crossing ends carrier c's work tracker
  /\ c \notin retired
  /\ retired' = retired \cup {c} /\ lost' = lost \cup {c}
  /\ UNCHANGED <<snap, active, dropped>>

JoinStart(j) ==       \* a Commit (switch or recovery) starts its join
  /\ j \notin active
  /\ active' = active \cup {j} /\ snap' = [snap EXCEPT ![j] = lost]
  /\ UNCHANGED <<lost, retired, dropped>>

JoinEnd(j) ==         \* its joined works returned; the Commit may be acked
  /\ j \in active
  /\ LET removed == IF GIdentity THEN snap[j] ELSE lost IN
       /\ lost' = lost \ removed
       /\ dropped' = dropped \cup (removed \ snap[j])
  /\ active' = active \ {j} /\ snap' = [snap EXCEPT ![j] = {}]
  /\ UNCHANGED retired

Done == retired = Carriers /\ active = {} /\ UNCHANGED vars

Next == (\E c \in Carriers : Retire(c)) \/ (\E j \in Joiners : JoinStart(j) \/ JoinEnd(j)) \/ Done

Spec == Init /\ [][Next]_vars

\* Every retired carrier's work is joined before it leaves the lost list:
\* no Commit is acked over work another joiner forgot.
NoUnjoinedDrop == dropped = {}

TypeOK == lost \subseteq retired /\ active \subseteq Joiners
=============================================================================
