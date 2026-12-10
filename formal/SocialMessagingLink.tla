-------------------------- MODULE SocialMessagingLink --------------------------
EXTENDS Naturals, FiniteSets
VARIABLES sig, reg, num, waba, linkedIn, leak
vars == <<sig, reg, num, waba, linkedIn, leak>>
Tokens == {"t1","t2","t3"}
Regions == {"r1","r2"}
Numbers == {"n1","n2","n3"}
Quota == 2       \* stands for the documented 25 WABAs per Region
PendingLimit == 2 \* stands for the simulator's 25 unfinished signups per Region

\* sig is the state of each signup token, reg and num the Region and fixture
\* number it was issued for, waba the WABA it created, linkedIn the Region the
\* finalization ran in. leak records a refused call that changed state.
Init == /\ sig=[t \in Tokens |-> "none"] /\ reg=[t \in Tokens |-> "r1"] /\ num=[t \in Tokens |-> "n1"]
        /\ waba=[t \in Tokens |-> "none"] /\ linkedIn=[t \in Tokens |-> "r1"] /\ leak=FALSE

Linked(r, n) == \E t \in Tokens : waba[t]="linked" /\ linkedIn[t]=r /\ num[t]=n
Count(r) == Cardinality({t \in Tokens : waba[t]="linked" /\ linkedIn[t]=r})
Pending(r) == Cardinality({t \in Tokens : sig[t]="pending" /\ reg[t]=r})

Signup(t, r, n, allowed) ==
  LET ok == allowed /\ ~Linked(r, n) /\ Pending(r) < PendingLimit IN
  /\ sig[t]="none"
  /\ IF ok THEN /\ sig'=[sig EXCEPT ![t]="pending"] /\ reg'=[reg EXCEPT ![t]=r] /\ num'=[num EXCEPT ![t]=n]
                /\ UNCHANGED <<waba, linkedIn, leak>>
           ELSE UNCHANGED vars

Finalize(t, r, allowed) ==
  LET ok == allowed /\ reg[t]=r /\ ~Linked(r, num[t]) /\ Count(r) < Quota IN
  /\ sig[t]="pending"
  /\ IF ok THEN /\ sig'=[sig EXCEPT ![t]="used"] /\ waba'=[waba EXCEPT ![t]="linked"]
                /\ linkedIn'=[linkedIn EXCEPT ![t]=r] /\ leak'=(leak \/ ~allowed)
                /\ UNCHANGED <<reg, num>>
           ELSE UNCHANGED vars

Expire(t) == /\ sig[t]="pending" /\ sig'=[sig EXCEPT ![t]="expired"] /\ UNCHANGED <<reg, num, waba, linkedIn, leak>>

Disassociate(t, r, allowed) ==
  LET ok == allowed /\ linkedIn[t]=r IN
  /\ waba[t]="linked"
  /\ IF ok THEN /\ waba'=[waba EXCEPT ![t]="removed"] /\ leak'=(leak \/ ~allowed)
                /\ UNCHANGED <<sig, reg, num, linkedIn>>
           ELSE UNCHANGED vars

Next == \/ \E t \in Tokens, r \in Regions, n \in Numbers, a \in BOOLEAN : Signup(t, r, n, a)
        \/ \E t \in Tokens, r \in Regions, a \in BOOLEAN : Finalize(t, r, a) \/ Disassociate(t, r, a)
        \/ \E t \in Tokens : Expire(t)
        \/ UNCHANGED vars

TypeOK == /\ sig \in [Tokens -> {"none","pending","used","expired"}] /\ reg \in [Tokens -> Regions]
          /\ num \in [Tokens -> Numbers] /\ waba \in [Tokens -> {"none","linked","removed"}]
          /\ linkedIn \in [Tokens -> Regions] /\ leak \in BOOLEAN
TokenSingleUse == \A t \in Tokens : waba[t]#"none" => sig[t]="used"
NumberLinkedOncePerRegion == \A s, t \in Tokens :
  (s#t /\ waba[s]="linked" /\ waba[t]="linked" /\ linkedIn[s]=linkedIn[t]) => num[s]#num[t]
WABAQuota == \A r \in Regions : Count(r) <= Quota
PendingBound == \A r \in Regions : Pending(r) <= PendingLimit
RegionBoundToken == \A t \in Tokens : waba[t]#"none" => linkedIn[t]=reg[t]
DeniedChangesNothing == ~leak
=============================================================================
