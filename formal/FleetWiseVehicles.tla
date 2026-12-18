------------------------- MODULE FleetWiseVehicles -------------------------
EXTENDS Naturals, FiniteSets
\* One signal catalog of two signals, one vehicle model and one decoder
\* manifest of that model, one vehicle, one fleet and one campaign that
\* targets the vehicle. Every request carries an independent authorization
\* outcome; a refused request must change nothing.
VARIABLES catalog, model, decoder, vehicle, fleet, campaign, before, lastOp
vars == <<catalog, model, decoder, vehicle, fleet, campaign, before, lastOp>>
Signals == {"s1", "s2"}
\* UpdateCampaign actions with the status they leave and the status they reach.
Moves == {<<"APPROVE", "WAITING", "RUNNING">>, <<"SUSPEND", "RUNNING", "SUSPENDED">>, <<"RESUME", "SUSPENDED", "RUNNING">>}
State == <<catalog, model, decoder, vehicle, fleet, campaign>>
Op(k, a, from, to) == [k |-> k, a |-> a, from |-> from, to |-> to]
NoModel == [live |-> FALSE, nodes |-> {}, status |-> "DRAFT"]
NoDecoder == [live |-> FALSE, decoded |-> {}, status |-> "DRAFT"]

Init == /\ catalog = Signals /\ model = NoModel /\ decoder = NoDecoder
        /\ vehicle = FALSE /\ fleet = [live |-> TRUE, members |-> {}]
        /\ campaign = [live |-> FALSE, status |-> "WAITING", signals |-> {}]
        /\ before = <<Signals, NoModel, NoDecoder, FALSE, [live |-> TRUE, members |-> {}], [live |-> FALSE, status |-> "WAITING", signals |-> {}]>>
        /\ lastOp = Op("none", TRUE, "-", "-")

Keep == before' = State
Refuse(k) == /\ Keep /\ lastOp' = Op("refused", FALSE, k, "-")
             /\ UNCHANGED <<catalog, model, decoder, vehicle, fleet, campaign>>
Done(k, a) == Keep /\ lastOp' = Op(k, a, "-", "-")

\* UpdateSignalCatalog removes a signal only when neither the campaign nor
\* the vehicle model uses it.
RemoveSignal(s, a) ==
  IF ~a \/ s \notin catalog \/ (campaign.live /\ s \in campaign.signals) \/ (model.live /\ s \in model.nodes) THEN Refuse("removeSignal")
  ELSE /\ Done("removeSignal", a) /\ catalog' = catalog \ {s}
       /\ UNCHANGED <<model, decoder, vehicle, fleet, campaign>>
AddSignal(s, a) ==
  IF ~a \/ s \in catalog THEN Refuse("addSignal")
  ELSE /\ Done("addSignal", a) /\ catalog' = catalog \cup {s}
       /\ UNCHANGED <<model, decoder, vehicle, fleet, campaign>>

CreateModel(ns, a) ==
  IF ~a \/ model.live \/ ~(ns \subseteq catalog) THEN Refuse("createModel")
  ELSE /\ Done("createModel", a) /\ model' = [live |-> TRUE, nodes |-> ns, status |-> "DRAFT"]
       /\ UNCHANGED <<catalog, decoder, vehicle, fleet, campaign>>
\* A DRAFT model that no vehicle uses gains a node or becomes ACTIVE.
EditModel(s, a) ==
  IF ~a \/ ~model.live \/ model.status = "ACTIVE" \/ vehicle \/ s \notin catalog THEN Refuse("editModel")
  ELSE /\ Done("editModel", a) /\ model' = [model EXCEPT !.nodes = @ \cup {s}]
       /\ UNCHANGED <<catalog, decoder, vehicle, fleet, campaign>>
\* A DRAFT model that no vehicle uses loses a node no decoder decodes.
DropModelNode(s, a) ==
  IF ~a \/ ~model.live \/ model.status = "ACTIVE" \/ vehicle \/ s \notin model.nodes \/ (decoder.live /\ s \in decoder.decoded) THEN Refuse("dropModelNode")
  ELSE /\ Done("dropModelNode", a) /\ model' = [model EXCEPT !.nodes = @ \ {s}]
       /\ UNCHANGED <<catalog, decoder, vehicle, fleet, campaign>>
ActivateModel(a) ==
  IF ~a \/ ~model.live \/ model.status = "ACTIVE" \/ vehicle THEN Refuse("activateModel")
  ELSE /\ Done("activateModel", a) /\ model' = [model EXCEPT !.status = "ACTIVE"]
       /\ UNCHANGED <<catalog, decoder, vehicle, fleet, campaign>>

CreateDecoder(a) ==
  IF ~a \/ ~model.live \/ decoder.live THEN Refuse("createDecoder")
  ELSE /\ Done("createDecoder", a) /\ decoder' = [live |-> TRUE, decoded |-> {}, status |-> "DRAFT"]
       /\ UNCHANGED <<catalog, model, vehicle, fleet, campaign>>
\* A DRAFT decoder manifest decodes only signals of its model.
Decode(s, a) ==
  IF ~a \/ ~decoder.live \/ decoder.status = "ACTIVE" \/ vehicle \/ s \notin model.nodes THEN Refuse("decode")
  ELSE /\ Done("decode", a) /\ decoder' = [decoder EXCEPT !.decoded = @ \cup {s}]
       /\ UNCHANGED <<catalog, model, vehicle, fleet, campaign>>
\* Activation needs a decoder for every signal of the model.
ActivateDecoder(a) ==
  IF ~a \/ ~decoder.live \/ decoder.status = "ACTIVE" \/ vehicle \/ ~(model.nodes \subseteq decoder.decoded) THEN Refuse("activateDecoder")
  ELSE /\ Done("activateDecoder", a) /\ decoder' = [decoder EXCEPT !.status = "ACTIVE"]
       /\ UNCHANGED <<catalog, model, vehicle, fleet, campaign>>

\* A vehicle needs ACTIVE manifests and a decoder for every model signal.
CreateVehicle(a) ==
  IF ~a \/ vehicle \/ ~model.live \/ ~decoder.live \/ model.status # "ACTIVE" \/ decoder.status # "ACTIVE" \/ ~(model.nodes \subseteq decoder.decoded) THEN Refuse("createVehicle")
  ELSE /\ Done("createVehicle", a) /\ vehicle' = TRUE
       /\ UNCHANGED <<catalog, model, decoder, fleet, campaign>>
\* Deleting the vehicle also removes it from the fleet; a vehicle that the
\* campaign targets cannot be deleted.
DeleteVehicle(a) ==
  IF ~a \/ ~vehicle \/ campaign.live THEN Refuse("deleteVehicle")
  ELSE /\ Done("deleteVehicle", a) /\ vehicle' = FALSE /\ fleet' = [fleet EXCEPT !.members = {}]
       /\ UNCHANGED <<catalog, model, decoder, campaign>>
DeleteDecoder(a) ==
  IF ~a \/ ~decoder.live \/ vehicle THEN Refuse("deleteDecoder")
  ELSE /\ Done("deleteDecoder", a) /\ decoder' = NoDecoder
       /\ UNCHANGED <<catalog, model, vehicle, fleet, campaign>>
DeleteModel(a) ==
  IF ~a \/ ~model.live \/ vehicle \/ decoder.live THEN Refuse("deleteModel")
  ELSE /\ Done("deleteModel", a) /\ model' = NoModel
       /\ UNCHANGED <<catalog, decoder, vehicle, fleet, campaign>>

Associate(a) ==
  IF ~a \/ ~vehicle \/ ~fleet.live THEN Refuse("associate")
  ELSE /\ Done("associate", a) /\ fleet' = [fleet EXCEPT !.members = {"v1"}]
       /\ UNCHANGED <<catalog, model, decoder, vehicle, campaign>>
DeleteFleet(a) ==
  IF ~a \/ ~fleet.live \/ fleet.members # {} THEN Refuse("deleteFleet")
  ELSE /\ Done("deleteFleet", a) /\ fleet' = [fleet EXCEPT !.live = FALSE]
       /\ UNCHANGED <<catalog, model, decoder, vehicle, campaign>>

\* CreateCampaign targets the live vehicle and collects signals of the catalog.
CreateCampaign(ss, a) ==
  IF ~a \/ campaign.live \/ ~vehicle \/ ~(ss \subseteq catalog) THEN Refuse("createCampaign")
  ELSE /\ Keep /\ lastOp' = Op("createCampaign", a, "-", "WAITING")
       /\ campaign' = [live |-> TRUE, status |-> "WAITING", signals |-> ss]
       /\ UNCHANGED <<catalog, model, decoder, vehicle, fleet>>
UpdateCampaign(act, a) ==
  LET m == {x \in Moves : x[1] = act}
  IN IF ~a \/ ~campaign.live \/ ~(\E x \in m : x[2] = campaign.status) THEN Refuse("updateCampaign")
     ELSE \E x \in m : x[2] = campaign.status
        /\ Keep /\ lastOp' = Op("updateCampaign", a, campaign.status, x[3])
        /\ campaign' = [campaign EXCEPT !.status = x[3]]
        /\ UNCHANGED <<catalog, model, decoder, vehicle, fleet>>
DeleteCampaign(a) ==
  IF ~a \/ ~campaign.live THEN Refuse("deleteCampaign")
  ELSE /\ Done("deleteCampaign", a) /\ campaign' = [live |-> FALSE, status |-> "WAITING", signals |-> {}]
       /\ UNCHANGED <<catalog, model, decoder, vehicle, fleet>>

Next == \E a \in BOOLEAN :
          \/ \E s \in Signals : RemoveSignal(s, a) \/ AddSignal(s, a) \/ EditModel(s, a) \/ DropModelNode(s, a) \/ Decode(s, a)
          \/ \E ns \in SUBSET Signals : CreateModel(ns, a)
          \/ ActivateModel(a) \/ CreateDecoder(a) \/ ActivateDecoder(a)
          \/ CreateVehicle(a) \/ DeleteVehicle(a) \/ DeleteDecoder(a) \/ DeleteModel(a)
          \/ Associate(a) \/ DeleteFleet(a)
          \/ \E ss \in {{"s1"}, Signals} : CreateCampaign(ss, a)
          \/ \E act \in {"APPROVE", "SUSPEND", "RESUME"} : UpdateCampaign(act, a)
          \/ DeleteCampaign(a)

TypeOK == /\ catalog \subseteq Signals /\ model.nodes \subseteq Signals /\ decoder.decoded \subseteq Signals
          /\ model.status \in {"DRAFT", "ACTIVE"} /\ decoder.status \in {"DRAFT", "ACTIVE"}
          /\ vehicle \in BOOLEAN /\ fleet.members \subseteq {"v1"} /\ campaign.status \in {"WAITING", "RUNNING", "SUSPENDED"}

RefusedFrame == lastOp.k = "refused" => before = State
AuthorizedOnly == lastOp.k # "refused" => lastOp.a
\* A vehicle model's nodes stay in its signal catalog.
ModelInCatalog == model.live => model.nodes \subseteq catalog
\* A decoder manifest belongs to a live model and decodes only its signals.
DecoderInModel == decoder.live => model.live /\ decoder.decoded \subseteq model.nodes
\* A vehicle has an ACTIVE model and an ACTIVE decoder manifest that
\* decodes every signal of the model.
VehicleNeedsActive == vehicle => model.live /\ decoder.live /\ model.status = "ACTIVE" /\ decoder.status = "ACTIVE"
VehicleDecoded == vehicle => model.nodes \subseteq decoder.decoded
\* A fleet holds only the live vehicle, and a deleted fleet held none.
FleetMembersLive == fleet.members # {} => vehicle /\ fleet.live
\* A campaign moves only along the documented actions.
CampaignMovesOnly == lastOp.k = "updateCampaign" => \E x \in Moves : x[2] = lastOp.from /\ x[3] = lastOp.to
\* A campaign collects only signals of the catalog, for as long as it lives.
CampaignSignalsKnown == campaign.live => campaign.signals \subseteq catalog
\* A campaign's target stays live while the campaign does.
CampaignTargetLive == campaign.live => vehicle
==============================================================================
