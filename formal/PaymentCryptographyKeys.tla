----------------------- MODULE PaymentCryptographyKeys -----------------------
EXTENDS Naturals
CONSTANTS MaxClock, MaxWait
VARIABLES clock, created, enabled, deadline, material, alias, result, via, seenState, seenEnabled, seenAlias, completed
vars == <<clock,created,enabled,deadline,material,alias,result,via,seenState,seenEnabled,seenAlias,completed>>

\* The key state is never stored: every read derives it from the deadline and the clock.
State == IF ~created THEN "absent" ELSE IF deadline=0 THEN "complete" ELSE IF clock<deadline THEN "pending" ELSE "deleted"
States == {"absent","complete","pending","deleted"}

Init == /\ clock=0 /\ created=FALSE /\ enabled=FALSE /\ deadline=0 /\ material=FALSE /\ alias="none"
        /\ result="none" /\ via=FALSE /\ seenState="absent" /\ seenEnabled=FALSE /\ seenAlias="none" /\ completed=FALSE

Create == /\ ~created /\ created'=TRUE /\ enabled'=TRUE /\ material'=TRUE
          /\ UNCHANGED <<clock,deadline,alias,result,via,seenState,seenEnabled,seenAlias,completed>>
Stop == /\ State="complete" /\ enabled'=FALSE
        /\ UNCHANGED <<clock,created,deadline,material,alias,result,via,seenState,seenEnabled,seenAlias,completed>>
Start == /\ State="complete" /\ enabled'=TRUE
         /\ UNCHANGED <<clock,created,deadline,material,alias,result,via,seenState,seenEnabled,seenAlias,completed>>
Delete(wait) == /\ State="complete" /\ enabled'=FALSE /\ deadline'=clock+wait
                /\ UNCHANGED <<clock,created,material,alias,result,via,seenState,seenEnabled,seenAlias,completed>>
Restore == /\ State="pending" /\ deadline'=0
           /\ UNCHANGED <<clock,created,enabled,material,alias,result,via,seenState,seenEnabled,seenAlias,completed>>
Tick == /\ clock<MaxClock /\ clock'=clock+1
        /\ completed'=(completed \/ (created /\ deadline#0 /\ clock+1>=deadline))
        /\ UNCHANGED <<created,enabled,deadline,material,alias,result,via,seenState,seenEnabled,seenAlias>>
\* The next CreateKey of the Region erases the material of keys whose deletion has completed.
Erase == /\ State="deleted" /\ material'=FALSE
         /\ UNCHANGED <<clock,created,enabled,deadline,alias,result,via,seenState,seenEnabled,seenAlias,completed>>
Associate == /\ State \in {"complete","pending"} /\ alias'="key"
             /\ UNCHANGED <<clock,created,enabled,deadline,material,result,via,seenState,seenEnabled,seenAlias,completed>>
Dissociate == /\ alias'="unassigned"
              /\ UNCHANGED <<clock,created,enabled,deadline,material,result,via,seenState,seenEnabled,seenAlias,completed>>
\* A cryptographic request by key ARN or through the alias.
Use(byAlias) ==
  LET named == ~byAlias \/ alias="key"
      usable == State="complete" /\ enabled
  IN /\ result'=IF named /\ usable THEN "ok" ELSE "refused"
     /\ via'=byAlias /\ seenState'=State /\ seenEnabled'=enabled /\ seenAlias'=alias
     /\ UNCHANGED <<clock,created,enabled,deadline,material,alias,completed>>

Next == Create \/ Stop \/ Start \/ (\E w \in 1..MaxWait : Delete(w)) \/ Restore \/ Tick \/ Erase
        \/ Associate \/ Dissociate \/ (\E a \in BOOLEAN : Use(a))

TypeOK == /\ clock \in 0..MaxClock /\ deadline \in 0..(MaxClock+MaxWait) /\ created \in BOOLEAN /\ enabled \in BOOLEAN
          /\ material \in BOOLEAN /\ alias \in {"none","unassigned","key"} /\ result \in {"none","ok","refused"}
          /\ via \in BOOLEAN /\ seenState \in States /\ seenEnabled \in BOOLEAN /\ completed \in BOOLEAN
UseNeedsEnabledLiveKey == result="ok" => (seenState="complete" /\ seenEnabled)
AliasUseNeedsAssociation == (result="ok" /\ via) => seenAlias="key"
PendingKeyIsDisabled == State="pending" => ~enabled
DeletionIsFinal == completed => State="deleted"
MaterialErasedOnlyAfterDeletion == (created /\ ~material) => State="deleted"
=============================================================================
