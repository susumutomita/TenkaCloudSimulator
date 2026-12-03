------------------------ MODULE RegionalLicenseView ------------------------
EXTENDS Naturals
VARIABLES phase, view, issued, visible, valid, old
vars == <<phase,view,issued,visible,valid,old>>
Init == /\ phase="idle" /\ view \in 0..1 /\ issued=2 /\ visible=2 /\ valid=FALSE /\ old=2
Start == /\ phase \in {"idle","finished","switched"} /\ phase'="pending"
         /\ issued'=view /\ old'=visible /\ UNCHANGED <<view,visible,valid>>
Switch == /\ phase \in {"pending","finished"} /\ phase'="switched"
          /\ view'=1-view /\ visible'=2 /\ old'=2 /\ UNCHANGED <<issued,valid>>
Finish(done,typed,target,readBack) ==
 LET current == issued=view
     ok == current /\ done /\ typed /\ target /\ readBack
 IN /\ phase \in {"pending","switched"} /\ phase'="finished" /\ old'=visible
    /\ valid'=(issued=view /\ done /\ typed /\ target /\ readBack)
    /\ visible'=IF ok THEN issued ELSE visible
    /\ UNCHANGED <<issued,view>>
Next == Start \/ Switch \/ (\E d,t,g,r \in BOOLEAN : Finish(d,t,g,r)) \/ UNCHANGED vars
TypeOK == /\ phase \in {"idle","pending","finished","switched"} /\ view \in 0..1 /\ visible \in 0..2
SwitchClears == phase="switched" => visible=2
RejectedFrame == (phase="finished" /\ ~valid) => visible=old
ConfirmedRead == (phase="finished" /\ valid) => visible=issued
OwnScopeOnly == visible=2 \/ visible=view
===========================================================================
