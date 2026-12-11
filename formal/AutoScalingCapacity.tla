------------------------- MODULE AutoScalingCapacity -------------------------
EXTENDS Integers
VARIABLES clock, lc, group, min, max, desired, until, last, pre, honored,
          wasCooling, kind, at
vars == <<clock,lc,group,min,max,desired,until,last,pre,honored,wasCooling,kind,at>>
Sizes == 0..2
Adjustments == {-2,-1,1,2}
DefaultCooldown == 2
PolicyCooldown == 1
Cooling == clock < until
Snapshot == <<lc,group,min,max,desired,until>>
Clamp(x,lo,hi) == IF x < lo THEN lo ELSE IF x > hi THEN hi ELSE x
Length(k) == IF k="policyOwn" THEN PolicyCooldown ELSE DefaultCooldown

Init == /\ clock=0 /\ lc=FALSE /\ group=FALSE /\ min=0 /\ max=0 /\ desired=0 /\ until=0
        /\ last="none" /\ pre = <<FALSE,FALSE,0,0,0,0>> /\ honored=FALSE /\ wasCooling=FALSE
        /\ kind="none" /\ at=0

Tick == /\ clock < 4 /\ clock'=clock+1
        /\ UNCHANGED <<lc,group,min,max,desired,until,last,pre,honored,wasCooling,kind,at>>

Refuse == /\ last'="refused"
          /\ UNCHANGED <<clock,lc,group,min,max,desired,until,honored,wasCooling,kind,at>>

\* A change of DesiredCapacity starts a cooldown; the same capacity changes nothing.
Apply(n,k,honor) ==
  /\ honored'=honor /\ wasCooling'=Cooling /\ kind'=k /\ at'=clock
  /\ IF n # desired
        THEN /\ desired'=n /\ until'=clock+Length(k) /\ last'="applied"
        ELSE /\ last'="same" /\ UNCHANGED <<desired,until>>
  /\ UNCHANGED <<clock,lc,group,min,max>>

CreateLaunch == /\ ~lc /\ lc'=TRUE /\ pre'=Snapshot /\ last'="other"
                /\ UNCHANGED <<clock,group,min,max,desired,until,honored,wasCooling,kind,at>>

DeleteLaunch(permit) ==
  /\ lc /\ pre'=Snapshot
  /\ IF permit /\ ~group
        THEN /\ lc'=FALSE /\ last'="other"
             /\ UNCHANGED <<clock,group,min,max,desired,until,honored,wasCooling,kind,at>>
        ELSE Refuse /\ UNCHANGED lc

CreateGroup(permit,lo,hi,n) ==
  /\ ~group /\ pre'=Snapshot
  /\ IF permit /\ lc /\ lo <= n /\ n <= hi
        THEN /\ group'=TRUE /\ min'=lo /\ max'=hi /\ desired'=n /\ until'=0 /\ last'="other"
             /\ UNCHANGED <<clock,lc,honored,wasCooling,kind,at>>
        ELSE Refuse /\ UNCHANGED <<group,min,max,desired,until>>

DeleteGroup(permit) ==
  /\ group /\ pre'=Snapshot
  /\ IF permit
        THEN /\ group'=FALSE /\ min'=0 /\ max'=0 /\ desired'=0 /\ until'=0 /\ last'="other"
             /\ UNCHANGED <<clock,lc,honored,wasCooling,kind,at>>
        ELSE Refuse /\ UNCHANGED <<group,min,max,desired,until>>

SetDesired(permit,n,honor) ==
  /\ group /\ pre'=Snapshot
  /\ IF permit /\ min <= n /\ n <= max /\ ~(honor /\ Cooling)
        THEN Apply(n,"manual",honor)
        ELSE Refuse

\* A simple scaling policy: the adjustment is held at the limits of the group.
Execute(permit,adjustment,honor,own) ==
  /\ group /\ pre'=Snapshot
  /\ IF permit /\ ~(honor /\ Cooling)
        THEN Apply(Clamp(desired+adjustment,min,max),IF own THEN "policyOwn" ELSE "policyDefault",honor)
        ELSE Refuse

\* New limits without DesiredCapacity move the capacity to the nearer bound.
Update(permit,lo,hi) ==
  /\ group /\ pre'=Snapshot
  /\ IF permit /\ lo <= hi
        THEN /\ min'=lo /\ max'=hi /\ honored'=FALSE /\ wasCooling'=Cooling /\ kind'="update" /\ at'=clock
             /\ desired'=Clamp(desired,lo,hi)
             /\ IF Clamp(desired,lo,hi) # desired
                   THEN until'=clock+Length("update") /\ last'="applied"
                   ELSE until'=until /\ last'="limits"
             /\ UNCHANGED <<clock,lc,group>>
        ELSE Refuse /\ UNCHANGED <<min,max,desired,until>>

Next == Tick \/ CreateLaunch
        \/ (\E p \in BOOLEAN : DeleteLaunch(p) \/ DeleteGroup(p))
        \/ (\E p \in BOOLEAN, lo,hi,n \in Sizes : CreateGroup(p,lo,hi,n))
        \/ (\E p,h \in BOOLEAN, n \in Sizes : SetDesired(p,n,h))
        \/ (\E p,h,o \in BOOLEAN, a \in Adjustments : Execute(p,a,h,o))
        \/ (\E p \in BOOLEAN, lo,hi \in Sizes : Update(p,lo,hi))
        \/ UNCHANGED vars

TypeOK == /\ clock \in 0..4 /\ lc \in BOOLEAN /\ group \in BOOLEAN
          /\ min \in Sizes /\ max \in Sizes /\ desired \in -2..4 /\ until \in 0..6
          /\ last \in {"none","other","refused","applied","same","limits"}
          /\ kind \in {"none","manual","policyOwn","policyDefault","update"}
DesiredWithinLimits == group => (min <= desired /\ desired <= max)
ReferenceHeld == group => lc
RefusedFrame == last="refused" => Snapshot=pre
HonoredCooldown == (last \in {"applied","same"} /\ honored) => ~wasCooling
CooldownFollowsChange == last="applied" => until = at + Length(kind)
SameCapacityFrame == last="same" => Snapshot=pre
=============================================================================
