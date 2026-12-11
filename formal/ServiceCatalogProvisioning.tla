---------------------- MODULE ServiceCatalogProvisioning ----------------------
\* One portfolio, one product version and one provisioned product of AWS
\* Service Catalog. A request reserves the provisioned product (UNDER_CHANGE,
\* record IN_PROGRESS), runs the stack request with no transaction held and
\* records the outcome; a stopped process leaves the reservation behind.
EXTENDS Naturals
VARIABLES portfolio, assoc, grant, version, pp, stack, record, busy, req,
          outcome, access, lastOp, refused, snap, retain, ignore, leaked
vars == <<portfolio,assoc,grant,version,pp,stack,record,busy,req,outcome,access,lastOp,refused,snap,retain,ignore,leaked>>

Init == /\ portfolio="live" /\ assoc=FALSE /\ grant=FALSE /\ version="active"
        /\ pp="none" /\ stack="none" /\ record="none" /\ busy=FALSE /\ req="idle"
        /\ outcome="ok" /\ access=FALSE /\ lastOp="none" /\ refused=FALSE
        /\ snap = <<"none","none","none">> /\ retain=FALSE /\ ignore=FALSE /\ leaked=FALSE

\* The status a reader sees: a reservation without a running request is ERROR.
Eff == IF pp="under" /\ ~busy THEN "error" ELSE pp

Admin == UNCHANGED <<pp,stack,record,busy,req,outcome,access,lastOp,refused,snap,retain,ignore,leaked>>
Associate(on) == /\ req="idle" /\ portfolio="live" /\ assoc'=on /\ UNCHANGED <<portfolio,grant,version>> /\ Admin
Grant(on) == /\ req="idle" /\ portfolio="live" /\ grant'=on /\ UNCHANGED <<portfolio,assoc,version>> /\ Admin
Guide(g) == /\ req="idle" /\ version'=g /\ UNCHANGED <<portfolio,assoc,grant>> /\ Admin
DeletePortfolio == /\ req="idle" /\ portfolio="live" /\ ~assoc /\ ~grant
                   /\ portfolio'="deleted" /\ UNCHANGED <<assoc,grant,version>> /\ Admin

Provision(iam, cfn) ==
  LET ok == iam /\ portfolio="live" /\ assoc /\ grant /\ version="active"
  IN /\ req="idle" /\ pp="none"
     /\ IF ok
        THEN /\ pp'="under" /\ record'="inprogress" /\ busy'=TRUE /\ req'="provision"
             /\ outcome'=(IF cfn THEN "ok" ELSE "failed") /\ access'=(iam /\ assoc /\ grant)
             /\ lastOp'="provision" /\ refused'=FALSE /\ UNCHANGED <<stack,snap>>
        ELSE /\ refused'=TRUE /\ snap' = <<pp,stack,record>>
             /\ UNCHANGED <<pp,stack,record,busy,req,outcome,access,lastOp>>
     /\ UNCHANGED <<portfolio,assoc,grant,version,retain,ignore,leaked>>

CreateStack == /\ req="provision" /\ busy
               /\ stack'=IF outcome="ok" THEN "exists" ELSE stack
               /\ req'="provisioned"
               /\ UNCHANGED <<portfolio,assoc,grant,version,pp,record,busy,outcome,access,lastOp,refused,snap,retain,ignore,leaked>>

FinishProvision == /\ req="provisioned" /\ busy
                   /\ pp'=IF outcome="ok" THEN "available" ELSE "error"
                   /\ record'=IF outcome="ok" THEN "succeeded" ELSE "failed"
                   /\ busy'=FALSE /\ req'="idle"
                   /\ UNCHANGED <<portfolio,assoc,grant,version,stack,outcome,access,lastOp,refused,snap,retain,ignore,leaked>>

\* The process stops while a request runs: no outcome is recorded.
Crash == /\ busy /\ busy'=FALSE /\ req'="idle"
         /\ UNCHANGED <<portfolio,assoc,grant,version,pp,stack,record,outcome,access,lastOp,refused,snap,retain,ignore,leaked>>

Terminate(deletes, ign, ret) ==
  /\ req="idle" /\ Eff \in {"available","error"}
  /\ pp'="under" /\ record'="inprogress" /\ busy'=TRUE /\ req'="terminate"
  /\ outcome'=IF deletes \/ stack="none" THEN "ok" ELSE "failed"
  /\ retain'=ret /\ ignore'=ign /\ lastOp'="terminate" /\ refused'=FALSE
  /\ UNCHANGED <<portfolio,assoc,grant,version,stack,access,snap,leaked>>

DeleteStack == /\ req="terminate" /\ busy
               /\ stack'=IF ~retain /\ outcome="ok" THEN "none" ELSE stack
               /\ req'="terminated"
               /\ UNCHANGED <<portfolio,assoc,grant,version,pp,record,busy,outcome,access,lastOp,refused,snap,retain,ignore,leaked>>

\* Removing the provisioned product hands a stack that is still there (kept by
\* RetainPhysicalResources or IgnoreErrors) to CloudFormation alone: leaked.
FinishTerminate == /\ req="terminated" /\ busy
                   /\ IF outcome="ok" \/ ignore \/ retain
                      THEN /\ pp'="none" /\ record'="succeeded" /\ access'=FALSE
                           /\ leaked'=(stack="exists") /\ stack'="none"
                      ELSE /\ pp'="error" /\ record'="failed"
                           /\ UNCHANGED <<access,leaked,stack>>
                   /\ busy'=FALSE /\ req'="idle"
                   /\ UNCHANGED <<portfolio,assoc,grant,version,outcome,lastOp,refused,snap,retain,ignore>>

Next == \/ \E on \in BOOLEAN : Associate(on) \/ Grant(on)
        \/ \E g \in {"active","deprecated"} : Guide(g)
        \/ DeletePortfolio
        \/ \E iam, cfn \in BOOLEAN : Provision(iam, cfn)
        \/ CreateStack \/ FinishProvision \/ Crash
        \/ \E d, i, r \in BOOLEAN : Terminate(d, i, r)
        \/ DeleteStack \/ FinishTerminate

TypeOK == /\ portfolio \in {"live","deleted"} /\ assoc \in BOOLEAN /\ grant \in BOOLEAN
          /\ pp \in {"none","under","available","error"} /\ stack \in {"none","exists"}
          /\ record \in {"none","inprogress","succeeded","failed"} /\ busy \in BOOLEAN
          /\ req \in {"idle","provision","provisioned","terminate","terminated"}
\* A refused provisioning changes neither the provisioned product, its stack nor its records.
RefusalFrame == refused => <<pp,stack,record>> = snap
\* A provisioned product exists only for an IAM-allowed caller with a granted launch path.
LaunchRequiresAccess == (pp # "none" /\ lastOp="provision") => access
\* AVAILABLE is reported only with a created stack and a SUCCEEDED record.
AvailableHasStack == pp="available" => stack="exists" /\ record="succeeded"
\* A failed stack request leaves no stack behind.
FailedProvisionNoStack == (lastOp="provision" /\ record="failed") => stack="none"
\* A reservation left by a stopped process reads as ERROR and can always be terminated.
InterruptedCanTerminate == (pp="under" /\ ~busy) => ENABLED (\E d, i, r \in BOOLEAN : Terminate(d, i, r))
\* A successful termination that neither retains nor ignores removes the stack.
TerminationRemovesStack == (lastOp="terminate" /\ record="succeeded" /\ ~retain /\ ~ignore) => ~leaked /\ pp="none"
\* A failed termination keeps the provisioned product, in ERROR, with its stack.
FailedTerminationKeepsProduct == (lastOp="terminate" /\ record="failed") => pp="error" /\ stack="exists"
\* A portfolio is deleted only without product and principal associations.
PortfolioDeleteGuard == portfolio="deleted" => ~assoc /\ ~grant
=============================================================================
