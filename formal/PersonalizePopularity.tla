------------------------- MODULE PersonalizePopularity -------------------------
\* Amazon Personalize in one Region: bulk imports of interactions into one
\* Interactions dataset, one Popularity-Count solution with two versions, one
\* campaign and GetRecommendations. Users and items are 1..2; a lower item
\* number wins a tie, as the item-ID order does in the simulator.
EXTENDS Naturals, FiniteSets
VARIABLES data, imported, sol, vst, snap, lastv, campaign, answer, op, prior
vars == <<data, imported, sol, vst, snap, lastv, campaign, answer, op, prior>>
Users == 1..2
Items == 1..2
Versions == 1..2
Pairs == Users \X Items
MinRecords == 4
Cap == 8
Zero == [p \in Pairs |-> 0]
NoRank == [i \in Items |-> 0]
\* F1: user 1 repeats item 1, so raw counts favor item 1 but distinct users favor item 2.
F1 == [p \in Pairs |-> CASE p = <<1,1>> -> 3 [] p = <<1,2>> -> 1 [] p = <<2,2>> -> 1 [] OTHER -> 0]
F2 == [p \in Pairs |-> CASE p = <<1,1>> -> 1 [] p = <<2,1>> -> 1 [] OTHER -> 0]
Files == {"F1", "F2", "Bad"}
File(f) == IF f = "F1" THEN F1 ELSE F2
RECURSIVE SumOver(_, _)
SumOver(d, S) == IF S = {} THEN 0 ELSE LET p == CHOOSE x \in S : TRUE IN d[p] + SumOver(d, S \ {p})
Total(d) == SumOver(d, Pairs)
DistinctUsers(d, i) == Cardinality({u \in Users : d[<<u, i>>] > 0})
Top(r) == CHOOSE i \in Items : \A j \in Items : r[i] > r[j] \/ (r[i] = r[j] /\ i <= j)
Snap == [data |-> data, imported |-> imported, sol |-> sol, vst |-> vst, snap |-> snap, campaign |-> campaign]

Init == /\ data = Zero /\ imported = FALSE /\ sol = FALSE /\ vst = [v \in Versions |-> "none"]
        /\ snap = [v \in Versions |-> NoRank] /\ lastv = 1 /\ campaign = 0 /\ answer = 0
        /\ op = "none" /\ prior = Snap

Import(f, full, allowed) ==
  LET new == IF full THEN File(f) ELSE [p \in Pairs |-> data[p] + File(f)[p]]
  IN /\ prior' = Snap /\ UNCHANGED <<sol, vst, snap, lastv, campaign, answer>>
     /\ IF ~allowed THEN op' = "denied" /\ UNCHANGED <<data, imported>>
        ELSE IF ~full /\ ~imported THEN op' = "refused" /\ UNCHANGED <<data, imported>>
        ELSE IF f = "Bad" \/ Total(new) > Cap THEN op' = "importFailed" /\ UNCHANGED <<data, imported>>
        ELSE /\ data' = new /\ imported' = TRUE
             /\ op' = IF full THEN "importedFull" ELSE "importedIncremental"

CreateSolution == /\ ~sol /\ sol' = TRUE /\ op' = "createSolution" /\ prior' = Snap
                  /\ UNCHANGED <<data, imported, vst, snap, lastv, campaign, answer>>

Train(v, allowed) ==
  /\ sol /\ vst[v] = "none" /\ prior' = Snap /\ UNCHANGED <<data, imported, sol, campaign, answer>>
  /\ IF ~allowed THEN op' = "denied" /\ UNCHANGED <<vst, snap, lastv>>
     ELSE /\ lastv' = v
          /\ IF Total(data) >= MinRecords
             THEN /\ vst' = [vst EXCEPT ![v] = "ACTIVE"] /\ op' = "trained"
                  /\ snap' = [snap EXCEPT ![v] = [i \in Items |-> Cardinality({u \in Users : data[<<u, i>>] > 0})]]
             ELSE /\ vst' = [vst EXCEPT ![v] = "FAILED"] /\ op' = "trainFailed" /\ UNCHANGED snap

Deploy(v) == /\ prior' = Snap /\ UNCHANGED <<data, imported, sol, vst, snap, lastv, answer>>
             /\ IF vst[v] = "ACTIVE" THEN campaign' = v /\ op' = "deployed"
                ELSE op' = "refused" /\ UNCHANGED campaign

Recommend == /\ campaign # 0 /\ answer' = Top(snap[campaign]) /\ op' = "recommended" /\ prior' = Snap
             /\ UNCHANGED <<data, imported, sol, vst, snap, lastv, campaign>>

DeleteCampaign == /\ campaign # 0 /\ campaign' = 0 /\ answer' = 0 /\ op' = "deleteCampaign" /\ prior' = Snap
                  /\ UNCHANGED <<data, imported, sol, vst, snap, lastv>>

DeleteSolution == /\ sol /\ prior' = Snap /\ UNCHANGED <<data, imported, lastv, answer, campaign>>
                  /\ IF campaign = 0
                     THEN /\ sol' = FALSE /\ vst' = [v \in Versions |-> "none"] /\ snap' = [v \in Versions |-> NoRank]
                          /\ op' = "deleteSolution"
                     ELSE /\ op' = "inUse" /\ UNCHANGED <<sol, vst, snap>>

Next == \/ \E f \in Files, full \in BOOLEAN, allowed \in BOOLEAN : Import(f, full, allowed)
        \/ CreateSolution
        \/ \E v \in Versions, allowed \in BOOLEAN : Train(v, allowed)
        \/ \E v \in Versions : Deploy(v)
        \/ Recommend \/ DeleteCampaign \/ DeleteSolution

TypeOK == /\ data \in [Pairs -> 0..Cap] /\ imported \in BOOLEAN /\ sol \in BOOLEAN
          /\ vst \in [Versions -> {"none", "ACTIVE", "FAILED"}] /\ snap \in [Versions -> [Items -> 0..Cap]]
          /\ campaign \in 0..2 /\ answer \in 0..2 /\ lastv \in Versions
DistinctUserRanking == op = "trained" => \A i \in Items : snap[lastv][i] = DistinctUsers(data, i)
TrainingMinimum == op = "trained" => MinRecords <= Total(data)
FailedTrainingKeepsNoRanking == \A v \in Versions : vst[v] # "ACTIVE" => snap[v] = NoRank
RefusalFrame == op \in {"denied", "refused", "importFailed", "inUse"} => Snap = prior
IncrementalAfterFull == op = "importedIncremental" => prior.imported
RowCap == Total(data) <= Cap
DeployedIsActive == campaign # 0 => vst[campaign] = "ACTIVE"
AnswerFromDeployedVersion == op = "recommended" => answer = Top(snap[campaign])
CampaignNeedsSolution == campaign # 0 => sol
=============================================================================
