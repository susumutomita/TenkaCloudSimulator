------------------- MODULE BeanstalkConfigurationTemplates -------------------
\* Elastic Beanstalk configuration templates and environment settings in one
\* Region, with a peer Region that has its own templates. Settings are
\* abstract values: "a" and "b" are valid option sets, "x" one the option
\* catalog refuses. An environment copies its settings when it is created
\* (given directly or from a template) and a configuration update is deployed
\* and fails, so the copy never changes afterwards.
EXTENDS Naturals, FiniteSets
CONSTANTS Names, Max
VARIABLES templates, env, settings, origin, last, legit, pre, peer, peerPre, lastRegion
vars == <<templates,env,settings,origin,last,legit,pre,peer,peerPre,lastRegion>>
Values == {"a","b"}
Absent == "absent"
Live == {n \in Names : templates[n] # Absent}
Snapshot == <<templates,env,settings,origin>>

Init == /\ templates=[n \in Names |-> Absent] /\ env="none" /\ settings="none" /\ origin="none"
        /\ last="none" /\ legit=TRUE /\ pre = <<[n \in Names |-> Absent],"none","none","none">>
        /\ peer=[n \in Names |-> Absent] /\ peerPre=[n \in Names |-> Absent] /\ lastRegion="main"

Main(change, permit, ok) ==
  /\ pre'=Snapshot /\ legit'=permit /\ lastRegion'="main" /\ peerPre'=peer /\ UNCHANGED peer
  /\ IF permit /\ ok THEN change /\ last'="accepted"
                     ELSE UNCHANGED <<templates,env,settings,origin>> /\ last'="refused"

\* A template from a value (a solution stack with option settings) or a copy
\* of another template; the name must be free, the value valid and the
\* Region below its template limit.
CreateTemplate(permit, n, value) ==
  Main(/\ templates'=[templates EXCEPT ![n]=value] /\ UNCHANGED <<env,settings,origin>>,
       permit, templates[n]=Absent /\ value \in Values /\ Cardinality(Live) < Max)
CopyTemplate(permit, n, from) ==
  Main(/\ templates'=[templates EXCEPT ![n]=templates[from]] /\ UNCHANGED <<env,settings,origin>>,
       permit, templates[n]=Absent /\ templates[from] # Absent /\ Cardinality(Live) < Max)
UpdateTemplate(permit, n, value) ==
  Main(/\ templates'=[templates EXCEPT ![n]=value] /\ UNCHANGED <<env,settings,origin>>,
       permit, templates[n] # Absent /\ value \in Values)
DeleteTemplate(permit, n) ==
  Main(/\ templates'=[templates EXCEPT ![n]=Absent] /\ UNCHANGED <<env,settings,origin>>,
       permit, templates[n] # Absent)
\* An environment from settings given directly ("a") or from a template.
CreateEnvironment(permit, source) ==
  Main(/\ env'="live" /\ UNCHANGED templates
       /\ settings'=(IF source="direct" THEN "a" ELSE templates[source])
       /\ origin'=(IF source="direct" THEN "direct" ELSE templates[source]),
       permit, env="none" /\ (source="direct" \/ templates[source] # Absent))
\* A configuration update (option settings or a template) of a valid value:
\* the deployment fails and the environment keeps its settings.
UpdateEnvironment(permit, value) ==
  Main(/\ env'="live" /\ UNCHANGED <<templates,settings,origin>>,
       permit, env="live" /\ value \in Values)
PeerCreateTemplate(n) ==
  /\ peer[n]=Absent /\ peerPre'=peer /\ peer'=[peer EXCEPT ![n]="a"] /\ lastRegion'="peer"
  /\ UNCHANGED <<templates,env,settings,origin,last,legit,pre>>

Next == \/ \E p \in BOOLEAN, n \in Names, v \in Values \cup {"x"} : CreateTemplate(p,n,v) \/ UpdateTemplate(p,n,v)
        \/ \E p \in BOOLEAN, n, m \in Names : CopyTemplate(p,n,m)
        \/ \E p \in BOOLEAN, n \in Names : DeleteTemplate(p,n)
        \/ \E p \in BOOLEAN, s \in Names \cup {"direct"} : CreateEnvironment(p,s)
        \/ \E p \in BOOLEAN, v \in Values \cup {"x"} : UpdateEnvironment(p,v)
        \/ \E n \in Names : PeerCreateTemplate(n)

TypeOK == /\ templates \in [Names -> Values \cup {"x",Absent}] /\ env \in {"none","live"}
          /\ settings \in Values \cup {"none"} /\ last \in {"none","accepted","refused"} /\ legit \in BOOLEAN
\* The Region never holds more templates than its limit.
TemplateLimit == Cardinality(Live) <= Max
\* Every stored template holds a valid option set.
OnlyValidTemplates == \A n \in Live : templates[n] \in Values
\* A refused or denied request changes nothing.
RefusedFrame == last="refused" => Snapshot=pre
\* Only an authorized request changes state.
OnlyLegitimateChanges == last="accepted" => legit
\* An environment keeps the settings it was created with: configuration
\* updates fail and template writes never reach it.
SettingsKeptAfterCreation == env="live" => settings=(IF origin="direct" THEN "a" ELSE origin)
\* A request in this Region never changes the peer Region's templates.
RegionIsolation == lastRegion="main" => peer=peerPre
=============================================================================
