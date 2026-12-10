--------------------- MODULE FirewallManagerShieldPolicy ---------------------
EXTENDS Naturals
VARIABLES org, gen, admin, sub, resources, protected, policy, prior, permit, lastOp, shown
vars == <<org,gen,admin,sub,resources,protected,policy,prior,permit,lastOp,shown>>
Targets == {"a","b"}
Modes == {"audit","remediate"}
Writes == {"associate","disassociate","putAudit","putRemediate","delete"}
NoPolicy == [mode |-> "none", scope |-> FALSE, org |-> 0]
Snapshot == [admin |-> admin, policy |-> policy, protected |-> protected]
InForce == org # 0 /\ admin = org
Violators == IF sub THEN resources \ protected ELSE resources

Init == /\ org=0 /\ gen=0 /\ admin=0 /\ sub=FALSE /\ resources={} /\ protected={}
        /\ policy=NoPolicy /\ permit=TRUE /\ lastOp="env" /\ shown={}
        /\ prior=[admin |-> 0, policy |-> NoPolicy, protected |-> {}]

Env == lastOp'="env" /\ UNCHANGED <<admin,policy,prior,permit,shown>>
CreateOrg == /\ org=0 /\ gen<2 /\ gen'=gen+1 /\ org'=gen+1 /\ Env
             /\ UNCHANGED <<sub,resources,protected>>
DeleteOrg == /\ org#0 /\ org'=0 /\ Env /\ UNCHANGED <<gen,sub,resources,protected>>
Subscribe == /\ ~sub /\ sub'=TRUE /\ protected'={} /\ Env /\ UNCHANGED <<org,gen,resources>>
Lapse == /\ sub /\ sub'=FALSE /\ Env /\ UNCHANGED <<org,gen,resources,protected>>
AddTarget(r) == /\ r \notin resources /\ resources'=resources \cup {r} /\ Env
                /\ UNCHANGED <<org,gen,sub,protected>>
Unprotect(r) == /\ sub /\ r \in protected /\ protected'=protected \ {r} /\ Env
                /\ UNCHANGED <<org,gen,sub,resources>>

Associate(allow) ==
  LET fresh == allow /\ org # 0 /\ admin # org
  IN /\ prior'=Snapshot /\ lastOp'="associate" /\ permit'=(allow /\ org # 0 /\ ~InForce)
     /\ admin'=IF fresh THEN org ELSE admin
     /\ policy'=IF fresh THEN NoPolicy ELSE policy
     /\ UNCHANGED <<org,gen,sub,resources,protected,shown>>

Disassociate(allow) ==
  LET gone == allow /\ InForce
  IN /\ prior'=Snapshot /\ lastOp'="disassociate" /\ permit'=(allow /\ org # 0 /\ admin = org)
     /\ admin'=IF gone THEN 0 ELSE admin
     /\ policy'=IF gone THEN [mode |-> "none", scope |-> FALSE, org |-> 0] ELSE policy
     /\ UNCHANGED <<org,gen,sub,resources,protected,shown>>

Put(allow,mode,scope) ==
  LET ok == allow /\ InForce /\ sub
      apply == ok /\ mode="remediate" /\ scope
  IN /\ prior'=Snapshot /\ permit'=(allow /\ org # 0 /\ admin = org /\ sub)
     /\ lastOp'=IF mode="remediate" THEN "putRemediate" ELSE "putAudit"
     /\ policy'=IF ok THEN [mode |-> mode, scope |-> scope, org |-> org] ELSE policy
     /\ protected'=IF apply THEN protected \cup resources ELSE protected
     /\ UNCHANGED <<org,gen,admin,sub,resources,shown>>

Delete(allow) ==
  LET removed == allow /\ InForce /\ policy.mode # "none"
  IN /\ prior'=Snapshot /\ lastOp'="delete"
     /\ permit'=(allow /\ org # 0 /\ admin = org /\ policy.mode # "none")
     /\ policy'=IF removed THEN NoPolicy ELSE policy
     /\ UNCHANGED <<org,gen,admin,sub,resources,protected,shown>>

Read == /\ InForce /\ policy.mode # "none" /\ policy.scope
        /\ lastOp'="read" /\ shown'=(IF sub THEN resources \ protected ELSE resources)
        /\ UNCHANGED <<org,gen,admin,sub,resources,protected,policy,prior,permit>>

Next == CreateOrg \/ DeleteOrg \/ Subscribe \/ Lapse \/ Read
        \/ (\E r \in Targets : AddTarget(r) \/ Unprotect(r))
        \/ (\E a \in BOOLEAN : Associate(a) \/ Disassociate(a) \/ Delete(a))
        \/ (\E a,s \in BOOLEAN, m \in Modes : Put(a,m,s))
        \/ UNCHANGED vars

TypeOK == /\ org \in 0..2 /\ gen \in 0..2 /\ admin \in 0..2 /\ sub \in BOOLEAN /\ permit \in BOOLEAN
          /\ resources \subseteq Targets /\ protected \subseteq Targets /\ shown \subseteq Targets
          /\ policy.mode \in Modes \cup {"none"} /\ lastOp \in Writes \cup {"env","read"}
RefusedWriteFrame == (lastOp \in Writes /\ ~permit) => Snapshot=prior
NoInheritedPolicy == (InForce /\ policy.mode # "none") => policy.org=org
DisassociationClears == (lastOp="disassociate" /\ permit) => (admin=0 /\ policy=NoPolicy)
RemediationProtects == (lastOp="putRemediate" /\ permit /\ policy.scope) => resources \subseteq protected
OnlyScopedRemediationProtects ==
  (lastOp \in Writes /\ ~(lastOp="putRemediate" /\ permit /\ policy.scope)) => protected=prior.protected
ComplianceOnRead == lastOp="read" => shown=Violators
=============================================================================
