-------------------- MODULE OrganizationsSCP --------------------
EXTENDS Naturals
Levels == {"root","ou","account"}
Modes == {"full","narrow","deny"}
Actions == {"org","self"}
VARIABLES policies, inside, answer, expected, lastTarget
vars == <<policies,inside,answer,expected,lastTarget>>
Init == /\ policies=[l \in Levels |-> "full"] /\ inside=FALSE
        /\ answer=FALSE /\ expected=FALSE /\ lastTarget="none"
Attach(l,mode) == /\ policies'=[policies EXCEPT ![l]=mode]
                  /\ UNCHANGED <<inside,answer,expected,lastTarget>>
Move == /\ inside'=~inside /\ UNCHANGED <<policies,answer,expected,lastTarget>>
Allows(l,a) == policies[l]="full" \/ (policies[l]="narrow" /\ a="org")
Read(role,a,iam,owner) ==
 LET applied == IF inside THEN Levels ELSE Levels\{"ou"}
     allow == \A level \in applied: Allows(level,a)
     member == role="member" /\ owner /\ allow
     result == iam /\ (role="management" \/ member)
     restricted == \E l \in Levels: (l#"ou" \/ inside) /\
                   (policies[l]="deny" \/ (policies[l]="narrow" /\ a="self"))
     reference == iam /\ (role="management" \/ (role="member" /\ owner /\ ~restricted))
 IN /\ answer'=result /\ expected'=reference
    /\ lastTarget'=(IF role="management" THEN "mgmt" ELSE IF role="member" THEN "member" ELSE "other")
    /\ UNCHANGED <<policies,inside>>
Next == (\E l \in Levels,m \in Modes: Attach(l,m)) \/ Move \/
        (\E r \in {"management","member","unbound"}, a \in Actions, i,o \in BOOLEAN: Read(r,a,i,o))
TypeOK == /\ policies \in [Levels -> Modes] /\ inside \in BOOLEAN /\ answer \in BOOLEAN
          /\ expected \in BOOLEAN /\ lastTarget \in {"none","mgmt","member","other"}
MemberDecision == lastTarget="member" => answer=expected
ManagementDecision == lastTarget="mgmt" => answer=expected
UnknownPrincipalDenied == lastTarget="other" => ~answer
====
