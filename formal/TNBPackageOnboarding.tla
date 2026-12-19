---------------------------- MODULE TNBPackageOnboarding ----------------------------
EXTENDS Naturals, FiniteSets
\* Telco Network Builder packages of one Region: function packages carry a
\* VNFD, network packages an NSD naming VNFDs, and network instances are
\* records on a network package. One request at a time; a refused request
\* changes nothing (stutter).
F == {"f1","f2"}
N == {"n1","n2"}
D == {"d1","d2"}
I == {"i1","i2","i3"}
Max == 2
VARIABLES fpOn, fpOp, fpD, fpUse, npOn, npOp, npRefs, npUse, inst
vars == <<fpOn,fpOp,fpD,fpUse,npOn,npOp,npRefs,npUse,inst>>

Init == /\ fpOn=[f \in F |-> "none"] /\ fpOp=[f \in F |-> "DISABLED"] /\ fpD=[f \in F |-> "-"]
        /\ fpUse=[f \in F |-> "NOT_IN_USE"] /\ npOn=[n \in N |-> "none"] /\ npOp=[n \in N |-> "DISABLED"]
        /\ npRefs=[n \in N |-> {}] /\ npUse=[n \in N |-> "NOT_IN_USE"] /\ inst=[i \in I |-> "none"]

Live == {i \in I : inst[i] # "none"}
Used(f, on, refs) == \E n \in N : on[n]="ONBOARDED" /\ fpD[f] \in refs[n]

CreateFP(f) == /\ fpOn[f]="none" /\ fpOn'=[fpOn EXCEPT ![f]="CREATED"] /\ fpOp'=[fpOp EXCEPT ![f]="DISABLED"]
               /\ fpD'=[fpD EXCEPT ![f]="-"] /\ fpUse'=[fpUse EXCEPT ![f]="NOT_IN_USE"]
               /\ UNCHANGED <<npOn,npOp,npRefs,npUse,inst>>
PutFP(f,d) == /\ fpOn[f]="CREATED"
              /\ \A g \in F \ {f} : fpOn[g]="ONBOARDED" => fpD[g] # d
              /\ fpOn'=[fpOn EXCEPT ![f]="ONBOARDED"] /\ fpD'=[fpD EXCEPT ![f]=d]
              /\ UNCHANGED <<fpOp,fpUse,npOn,npOp,npRefs,npUse,inst>>
SetFP(f,v) == /\ fpOn[f] # "none" /\ (v="ENABLED" => fpOn[f]="ONBOARDED")
              /\ fpOp'=[fpOp EXCEPT ![f]=v] /\ UNCHANGED <<fpOn,fpD,fpUse,npOn,npOp,npRefs,npUse,inst>>
DeleteFP(f) == /\ fpOn[f] # "none" /\ fpOp[f]="DISABLED" /\ fpUse[f]="NOT_IN_USE"
               /\ fpOn'=[fpOn EXCEPT ![f]="none"] /\ fpD'=[fpD EXCEPT ![f]="-"]
               /\ UNCHANGED <<fpOp,fpUse,npOn,npOp,npRefs,npUse,inst>>

CreateNP(n) == /\ npOn[n]="none" /\ npOn'=[npOn EXCEPT ![n]="CREATED"] /\ npOp'=[npOp EXCEPT ![n]="DISABLED"]
               /\ npRefs'=[npRefs EXCEPT ![n]={}] /\ npUse'=[npUse EXCEPT ![n]="NOT_IN_USE"]
               /\ UNCHANGED <<fpOn,fpOp,fpD,fpUse,inst>>
PutNP(n,R) == /\ npOn[n]="CREATED"
              /\ \A d \in R : \E f \in F : fpOn[f]="ONBOARDED" /\ fpD[f]=d
              /\ npOn'=[npOn EXCEPT ![n]="ONBOARDED"] /\ npRefs'=[npRefs EXCEPT ![n]=R]
              /\ fpUse'=[f \in F |-> IF fpOn[f]="ONBOARDED" /\ fpD[f] \in R THEN "IN_USE" ELSE fpUse[f]]
              /\ UNCHANGED <<fpOn,fpOp,fpD,npOp,npUse,inst>>
SetNP(n,v) == /\ npOn[n] # "none" /\ (v="ENABLED" => npOn[n]="ONBOARDED")
              /\ npOp'=[npOp EXCEPT ![n]=v] /\ UNCHANGED <<fpOn,fpOp,fpD,fpUse,npOn,npRefs,npUse,inst>>
DeleteNP(n) == /\ npOn[n] # "none" /\ npOp[n]="DISABLED" /\ npUse[n]="NOT_IN_USE"
               /\ npOn'=[npOn EXCEPT ![n]="none"] /\ npRefs'=[npRefs EXCEPT ![n]={}]
               /\ fpUse'=[f \in F |-> IF fpOn[f]="ONBOARDED" /\ Used(f, npOn', npRefs') THEN "IN_USE" ELSE "NOT_IN_USE"]
               /\ UNCHANGED <<fpOn,fpOp,fpD,npOp,npUse,inst>>

CreateInst(i,n) == /\ inst[i]="none" /\ npOn[n]="ONBOARDED" /\ npOp[n]="ENABLED"
                   /\ Cardinality(Live) < Max
                   /\ inst'=[inst EXCEPT ![i]=n] /\ npUse'=[npUse EXCEPT ![n]="IN_USE"]
                   /\ UNCHANGED <<fpOn,fpOp,fpD,fpUse,npOn,npOp,npRefs>>
DeleteInst(i) == /\ inst[i] # "none" /\ inst'=[inst EXCEPT ![i]="none"]
                 /\ npUse'=[npUse EXCEPT ![inst[i]]=IF \E j \in I \ {i} : inst[j]=inst[i] THEN "IN_USE" ELSE "NOT_IN_USE"]
                 /\ UNCHANGED <<fpOn,fpOp,fpD,fpUse,npOn,npOp,npRefs>>

Next == \/ \E f \in F : CreateFP(f) \/ DeleteFP(f) \/ (\E d \in D : PutFP(f,d)) \/ (\E v \in {"ENABLED","DISABLED"} : SetFP(f,v))
        \/ \E n \in N : CreateNP(n) \/ DeleteNP(n) \/ (\E R \in SUBSET D : PutNP(n,R)) \/ (\E v \in {"ENABLED","DISABLED"} : SetNP(n,v))
        \/ \E i \in I : DeleteInst(i) \/ (\E n \in N : CreateInst(i,n))
        \/ UNCHANGED vars

TypeOK == /\ fpOn \in [F -> {"none","CREATED","ONBOARDED"}] /\ fpOp \in [F -> {"DISABLED","ENABLED"}]
          /\ fpD \in [F -> D \cup {"-"}] /\ fpUse \in [F -> {"IN_USE","NOT_IN_USE"}]
          /\ npOn \in [N -> {"none","CREATED","ONBOARDED"}] /\ npOp \in [N -> {"DISABLED","ENABLED"}]
          /\ npRefs \in [N -> SUBSET D] /\ npUse \in [N -> {"IN_USE","NOT_IN_USE"}] /\ inst \in [I -> N \cup {"none"}]
EnabledOnboarded == /\ \A f \in F : fpOp[f]="ENABLED" => fpOn[f]="ONBOARDED"
                    /\ \A n \in N : npOp[n]="ENABLED" => npOn[n]="ONBOARDED"
UniqueVNFD == \A f, g \in F : (f # g /\ fpOn[f]="ONBOARDED" /\ fpOn[g]="ONBOARDED") => fpD[f] # fpD[g]
RefsResolved == \A n \in N : npOn[n]="ONBOARDED" => \A d \in npRefs[n] : \E f \in F : fpOn[f]="ONBOARDED" /\ fpD[f]=d
FunctionUsage == \A f \in F : fpUse[f]="IN_USE" <=> (fpOn[f]="ONBOARDED" /\ Used(f, npOn, npRefs))
NetworkUsage == \A n \in N : npUse[n]="IN_USE" <=> \E i \in I : inst[i]=n
InstanceTarget == \A i \in Live : npOn[inst[i]]="ONBOARDED"
InstanceQuota == Cardinality(Live) <= Max
DeletedClean == /\ \A f \in F : fpOn[f]="none" => fpD[f]="-"
                /\ \A n \in N : npOn[n]="none" => npRefs[n]={}
=============================================================================
