----------------------------- MODULE Rendezvous -----------------------------
(* device-slot v0.9.0 spec §8: the clock-free rendezvous ladder rv-<rgen>-<s>
   for one rgen. Two peers (A: Caller, B: Host) dial broker channels; the
   broker pairs a waiting socket with the complementary role, refuses a
   duplicate role (CF 1008; the Go broker closes), and keeps stale state: a
   ghost waiting socket whose TCP died unnoticed (it expires with the pending
   timeout) and, on the CF Worker, a dead paired Durable Object. Peer B may
   arrive late, after A lost sockets alone (the codex-02 gap). Rule selects
   the advance rule:
     "naive"  - s_base advances on refusal or on any close/connect failure;
     "remedy" - spec §8 candidate: advance only on refusal, re-dial the same
                s after the side's own connect failure;
     "lowest" - window = the lowest unrefused slots; a refusal is retried
                (it may be a ghost that expires), and a socket that falls
                outside the window is closed;
     "suspect"- "remedy", except that a refusal on a slot where this side
                itself lost a socket is not trusted until the broker's pending
                TTL has passed (its own ghost may hold the slot): it re-dials
                the same s instead of advancing or excluding it;
     "redial" - "suspect", and a pairing that fails (the peer was a ghost)
                changes nothing: the broker frees the channel when the
                attempt closes and the side re-dials the same s. Only a 1008
                refusal excludes a slot and advances s_base.
   BoundGhost selects what a connect that runs out its bound does when the
   upgrade was still in flight (the network delivers it later, so the
   broker parks this side's own ghost): "none" leaves it out; "unmarked"
   treats it as this side's own connect failure (the code before the
   F1relay15 fix: the later 1008 there is trusted and the slot excluded);
   "suspect" treats it like a socket lost without a close (the fix:
   RelayRecovery.handshake reports a bound that ran out as connected). *)
EXTENDS Naturals, FiniteSets

CONSTANTS MaxS, MaxFail, Broker, Rule, InitDead, BoundGhost, Skip, ClearFair

Peers == {"A", "B"}
S == 0..MaxS
Other(p) == IF p = "A" THEN "B" ELSE "A"
W(p) == IF p = "A" THEN "wA" ELSE "wB"     \* live waiting socket of p
G(p) == IF p = "A" THEN "gA" ELSE "gB"     \* ghost waiting socket of p

VARIABLES chan, present, waiting, refused, base, opened, fails, paired, suspect
vars == <<chan, present, waiting, refused, base, opened, fails, paired, suspect>>

Init ==
  /\ chan = [s \in S |-> IF s \in InitDead THEN "dead" ELSE "free"]
  /\ present = [p \in Peers |-> p = "A"]
  /\ waiting = [p \in Peers |-> {}]
  /\ refused = [p \in Peers |-> {}]
  /\ base = [p \in Peers |-> 0]
  /\ opened = [p \in Peers |-> 0]
  /\ fails = 0
  /\ paired = FALSE
  /\ suspect = [p \in Peers |-> {}]

Min(X) == CHOOSE x \in X : \A y \in X : x <= y
\* The k lowest elements of X (all of X when it has fewer).
RECURSIVE Lowest(_, _)
Lowest(X, k) == IF k = 0 \/ X = {} THEN {} ELSE {Min(X)} \cup Lowest(X \ {Min(X)}, k - 1)

Window(p) ==
  IF Rule = "lowest" THEN Lowest(S \ refused[p], opened[p] + 1)
  ELSE IF Skip THEN Lowest({s \in S : base[p] <= s} \ refused[p], opened[p] + 1)
  ELSE {s \in S : base[p] <= s /\ s <= base[p] + opened[p]} \ refused[p]

\* p's socket on s is refused or closed by the broker.
OnRefuse(p, s) ==
  IF Rule \in {"suspect", "redial"} /\ s \in suspect[p] THEN UNCHANGED <<refused, base>>
  ELSE IF Rule = "lowest"
  THEN /\ refused' = [refused EXCEPT ![p] = @ \cup {s}]
       /\ UNCHANGED base
  ELSE LET r == refused[p] \cup {s}
       IN IF s = base[p]
          THEN /\ base' = [base EXCEPT ![p] = Min({x \in 0..(MaxS + 1) : x > s /\ x \notin r})]
               /\ refused' = [refused EXCEPT ![p] = r]
          ELSE /\ refused' = [refused EXCEPT ![p] = r]
               /\ UNCHANGED base

\* p's socket on s attached and was then closed (a dead pairing, a lost
\* waiting socket): s_base advances (spec §8); another slot is re-dialed.
OnClose(p, s) ==
  IF s = base[p] /\ Rule # "lowest"
  THEN /\ base' = [base EXCEPT ![p] = Min({x \in 0..(MaxS + 1) : x > s /\ x \notin refused[p]})]
       /\ UNCHANGED refused
  ELSE UNCHANGED <<refused, base>>

Arrive(p) ==
  /\ ~present[p] /\ present' = [present EXCEPT ![p] = TRUE]
  /\ UNCHANGED <<chan, waiting, refused, base, opened, fails, paired>>
  /\ UNCHANGED suspect

Timer(p) ==            \* +600 ms and +1200 ms unpaired: widen the window
  /\ present[p] /\ ~paired /\ opened[p] < 2
  /\ opened' = [opened EXCEPT ![p] = @ + 1]
  /\ UNCHANGED <<chan, present, waiting, refused, base, fails, paired>>
  /\ UNCHANGED suspect

Dial(p, s) ==
  /\ present[p] /\ ~paired /\ s \in Window(p) /\ s \notin waiting[p]
  /\ CASE chan[s] = "free" ->
            /\ chan' = [chan EXCEPT ![s] = W(p)]
            /\ waiting' = [waiting EXCEPT ![p] = @ \cup {s}]
            /\ UNCHANGED <<refused, base, paired>>
       [] chan[s] = W(Other(p)) ->
            /\ paired' = TRUE
            /\ UNCHANGED <<chan, waiting, refused, base>>
       [] chan[s] = G(Other(p)) ->      \* paired with a dead peer, then closed
            /\ chan' = [chan EXCEPT ![s] = IF Broker = "cf" /\ Rule \notin {"redial", "redial_nosuspect"} THEN "dead" ELSE "free"]
            /\ IF Rule \in {"redial", "redial_nosuspect"} THEN UNCHANGED <<refused, base>> ELSE OnClose(p, s)
            /\ UNCHANGED <<waiting, paired>>
       [] OTHER ->                       \* own-role ghost or dead DO: refused
            /\ OnRefuse(p, s)
            /\ UNCHANGED <<chan, waiting, paired>>
  /\ UNCHANGED <<present, opened, fails>>
  /\ UNCHANGED suspect

LoseTCP(p, s) ==       \* a waiting socket dies; the broker may not notice
  /\ fails < MaxFail /\ s \in waiting[p] /\ ~paired
  /\ fails' = fails + 1
  /\ waiting' = [waiting EXCEPT ![p] = @ \ {s}]
  /\ \E st \in {"free", G(p)} : chan' = [chan EXCEPT ![s] = st]
  /\ IF Rule = "naive" THEN OnClose(p, s) ELSE UNCHANGED <<refused, base>>
  /\ suspect' = [suspect EXCEPT ![p] = @ \cup {s}]
  /\ UNCHANGED <<present, opened, paired>>

ConnectFail(p, s) ==   \* the side's own connect fails before the broker
  /\ fails < MaxFail /\ present[p] /\ ~paired
  /\ s \in Window(p) /\ s \notin waiting[p]
  /\ fails' = fails + 1
  /\ IF Rule = "naive" THEN OnClose(p, s) ELSE UNCHANGED <<refused, base>>
  /\ UNCHANGED <<chan, present, waiting, opened, paired>>
  /\ UNCHANGED suspect

BoundExpire(p, s) ==  \* the connect bound runs out; the upgrade lands later
  /\ BoundGhost # "none"
  /\ fails < MaxFail /\ present[p] /\ ~paired
  /\ s \in Window(p) /\ s \notin waiting[p] /\ chan[s] \in {"free", "dead"}
  /\ fails' = fails + 1
  /\ chan' = [chan EXCEPT ![s] = IF chan[s] = "dead" THEN "dead" ELSE G(p)]
  /\ suspect' = IF BoundGhost = "suspect" THEN [suspect EXCEPT ![p] = @ \cup {s}] ELSE suspect
  /\ IF Rule = "naive" THEN OnClose(p, s) ELSE UNCHANGED <<refused, base>>
  /\ UNCHANGED <<present, waiting, opened, paired>>

GhostExpire(s) ==      \* the broker's pending timeout drops a ghost
  /\ chan[s] \in {"gA", "gB"}
  /\ chan' = [chan EXCEPT ![s] = "free"]
  /\ UNCHANGED <<present, waiting, refused, base, opened, fails, paired>>
  /\ UNCHANGED suspect

Retry(p, s) ==         \* "lowest": a refused slot is dialed again later
  /\ Rule = "lowest" /\ present[p] /\ ~paired /\ s \in refused[p]
  /\ refused' = [refused EXCEPT ![p] = @ \ {s}]
  /\ UNCHANGED <<chan, present, waiting, base, opened, fails, paired>>
  /\ UNCHANGED suspect

CloseOutside(p, s) ==  \* "lowest": keep at most the window's sockets open
  /\ Rule = "lowest" /\ s \in waiting[p] /\ s \notin Window(p) /\ ~paired
  /\ waiting' = [waiting EXCEPT ![p] = @ \ {s}]
  /\ chan' = [chan EXCEPT ![s] = "free"]
  /\ UNCHANGED <<present, refused, base, opened, fails, paired>>
  /\ UNCHANGED suspect

SuspectClear(p, s) == \* the pending TTL passed: no ghost of p holds s now
  /\ s \in suspect[p] /\ chan[s] # G(p)
  /\ suspect' = [suspect EXCEPT ![p] = @ \ {s}]
  /\ UNCHANGED <<chan, present, waiting, refused, base, opened, fails, paired>>

Done == paired /\ UNCHANGED vars

Next ==
  \/ \E p \in Peers : Arrive(p) \/ Timer(p)
  \/ \E p \in Peers, s \in S :
       Dial(p, s) \/ LoseTCP(p, s) \/ ConnectFail(p, s) \/ BoundExpire(p, s)
       \/ Retry(p, s) \/ CloseOutside(p, s)
       \/ SuspectClear(p, s)
  \/ \E s \in S : GhostExpire(s)
  \/ Done

Fairness ==
  /\ \A p \in Peers : WF_vars(Arrive(p)) /\ WF_vars(Timer(p))
  /\ \A p \in Peers, s \in S : WF_vars(Dial(p, s)) /\ SF_vars(Retry(p, s)) /\ WF_vars(CloseOutside(p, s))
       /\ (ClearFair => WF_vars(SuspectClear(p, s)))
  /\ \A s \in S : WF_vars(GhostExpire(s))

Spec == Init /\ [][Next]_vars /\ Fairness

\* Both peers at the broker always pair eventually.
EventuallyPaired == <>paired

\* At most three waiting sockets per peer for one rgen (§8, §14).
SocketBound == \A p \in Peers : Cardinality(waiting[p]) <= 3

TypeOK == /\ chan \in [S -> {"free", "dead", "wA", "wB", "gA", "gB"}]
          /\ fails \in 0..MaxFail
=============================================================================
