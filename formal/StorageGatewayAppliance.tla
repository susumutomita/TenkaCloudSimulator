---------------------- MODULE StorageGatewayAppliance ----------------------
EXTENDS Naturals
\* The local appliance issues single-use activation keys per Region; a key
\* activates one gateway in its own Region before it expires. Tapes need a
\* running VTL gateway of the request's Region with cache; barcodes are never
\* reused in a Region; deleting a gateway removes its tapes; a shut-down
\* gateway takes no write; a denied or refused call changes nothing.
Keys == {"k1","k2","k3"}
KeyRegion == [k \in Keys |-> IF k = "k3" THEN "r2" ELSE "r1"]
Regions == {"r1","r2"}
Gateways == {"g1","g2"}
Barcodes == {"b1","b2"}
Types == {"VTL","FILE"}
VARIABLES keyState, gw, gwRegion, gwType, cache, by, fresh, tapes, made, shutWrite, lastAllow, changed
state == <<keyState, gw, gwRegion, gwType, cache, by, fresh, tapes, made, shutWrite>>
vars == <<state, lastAllow, changed>>

Init == /\ keyState = [k \in Keys |-> "none"]
        /\ gw = [g \in Gateways |-> "absent"]
        /\ gwRegion = [g \in Gateways |-> "r1"]
        /\ gwType = [g \in Gateways |-> "VTL"]
        /\ cache = [g \in Gateways |-> FALSE]
        /\ by = [g \in Gateways |-> "none"]
        /\ fresh = [g \in Gateways |-> TRUE]
        /\ tapes = {}
        /\ made = [p \in Regions \X Barcodes |-> 0]
        /\ shutWrite = FALSE /\ lastAllow = TRUE /\ changed = FALSE

Issue(k) == /\ keyState[k] = "none" /\ keyState' = [keyState EXCEPT ![k] = "issued"]
            /\ UNCHANGED <<gw, gwRegion, gwType, cache, by, fresh, tapes, made, shutWrite>>
            /\ lastAllow' = TRUE /\ changed' = FALSE
Expire(k) == /\ keyState[k] = "issued" /\ keyState' = [keyState EXCEPT ![k] = "expired"]
             /\ UNCHANGED <<gw, gwRegion, gwType, cache, by, fresh, tapes, made, shutWrite>>
             /\ lastAllow' = TRUE /\ changed' = FALSE

Activate(k, r, g, t, allow) ==
  LET ok == allow /\ gw[g] = "absent" /\ keyState[k] = "issued" /\ KeyRegion[k] = r
  IN /\ keyState' = IF ok THEN [keyState EXCEPT ![k] = "used"] ELSE keyState
     /\ gw' = IF ok THEN [gw EXCEPT ![g] = "running"] ELSE gw
     /\ gwRegion' = IF ok THEN [gwRegion EXCEPT ![g] = r] ELSE gwRegion
     /\ gwType' = IF ok THEN [gwType EXCEPT ![g] = t] ELSE gwType
     /\ by' = IF ok THEN [by EXCEPT ![g] = k] ELSE by
     /\ fresh' = IF ok THEN [fresh EXCEPT ![g] = keyState[k] = "issued" /\ KeyRegion[k] = r] ELSE fresh
     /\ UNCHANGED <<cache, tapes, made, shutWrite>>
     /\ lastAllow' = allow /\ changed' = (state' # state)

AddCache(r, g, allow) ==
  LET ok == allow /\ gw[g] = "running" /\ gwRegion[g] = r
  IN /\ cache' = IF ok THEN [cache EXCEPT ![g] = TRUE] ELSE cache
     /\ shutWrite' = (shutWrite \/ (ok /\ gw[g] = "shutdown"))
     /\ UNCHANGED <<keyState, gw, gwRegion, gwType, by, fresh, tapes, made>>
     /\ lastAllow' = allow /\ changed' = (state' # state)

CreateTape(r, g, b, allow) ==
  LET ok == allow /\ gw[g] = "running" /\ gwRegion[g] = r /\ gwType[g] = "VTL" /\ cache[g] /\ made[<<r, b>>] = 0
  IN /\ tapes' = IF ok THEN tapes \cup {<<b, g, r>>} ELSE tapes
     /\ made' = IF ok THEN [made EXCEPT ![<<r, b>>] = @ + 1] ELSE made
     /\ shutWrite' = (shutWrite \/ (ok /\ gw[g] = "shutdown"))
     /\ UNCHANGED <<keyState, gw, gwRegion, gwType, cache, by, fresh>>
     /\ lastAllow' = allow /\ changed' = (state' # state)

DeleteTape(r, g, b, allow) ==
  LET ok == allow /\ gw[g] = "running" /\ gwRegion[g] = r /\ <<b, g, r>> \in tapes
  IN /\ tapes' = IF ok THEN tapes \ {<<b, g, r>>} ELSE tapes
     /\ UNCHANGED <<keyState, gw, gwRegion, gwType, cache, by, fresh, made, shutWrite>>
     /\ lastAllow' = allow /\ changed' = (state' # state)

Shutdown(r, g, allow) ==
  LET ok == allow /\ gw[g] = "running" /\ gwRegion[g] = r /\ gwType[g] = "VTL"
  IN /\ gw' = IF ok THEN [gw EXCEPT ![g] = "shutdown"] ELSE gw
     /\ UNCHANGED <<keyState, gwRegion, gwType, cache, by, fresh, tapes, made, shutWrite>>
     /\ lastAllow' = allow /\ changed' = (state' # state)

Start(r, g, allow) ==
  LET ok == allow /\ gw[g] = "shutdown" /\ gwRegion[g] = r
  IN /\ gw' = IF ok THEN [gw EXCEPT ![g] = "running"] ELSE gw
     /\ UNCHANGED <<keyState, gwRegion, gwType, cache, by, fresh, tapes, made, shutWrite>>
     /\ lastAllow' = allow /\ changed' = (state' # state)

DeleteGateway(r, g, allow) ==
  LET ok == allow /\ gw[g] = "running" /\ gwRegion[g] = r
  IN /\ gw' = IF ok THEN [gw EXCEPT ![g] = "deleted"] ELSE gw
     /\ tapes' = IF ok THEN {t \in tapes : t[2] # g} ELSE tapes
     /\ UNCHANGED <<keyState, gwRegion, gwType, cache, by, fresh, made, shutWrite>>
     /\ lastAllow' = allow /\ changed' = (state' # state)

Next == \/ \E k \in Keys : Issue(k) \/ Expire(k)
        \/ \E k \in Keys, r \in Regions, g \in Gateways, t \in Types, a \in BOOLEAN : Activate(k, r, g, t, a)
        \/ \E r \in Regions, g \in Gateways, a \in BOOLEAN :
              AddCache(r, g, a) \/ Shutdown(r, g, a) \/ Start(r, g, a) \/ DeleteGateway(r, g, a)
        \/ \E r \in Regions, g \in Gateways, b \in Barcodes, a \in BOOLEAN : CreateTape(r, g, b, a) \/ DeleteTape(r, g, b, a)

Activated(g) == gw[g] # "absent"
TypeOK == /\ tapes \subseteq Barcodes \X Gateways \X Regions /\ made \in [Regions \X Barcodes -> 0..2]
KeySingleUse == \A g1, g2 \in Gateways : (g1 # g2 /\ Activated(g1) /\ Activated(g2)) => by[g1] # by[g2]
KeyFreshAndRegional == \A g \in Gateways : Activated(g) => fresh[g]
TapesNeedCachedVTL == \A t \in tapes : cache[t[2]] /\ gwType[t[2]] = "VTL"
TapeRegion == \A t \in tapes : t[3] = gwRegion[t[2]]
BarcodeOnce == \A p \in Regions \X Barcodes : made[p] <= 1
NoOrphanTapes == \A t \in tapes : gw[t[2]] \in {"running", "shutdown"}
ShutdownTakesNoWrite == ~shutWrite
FileGatewayNeverShutDown == \A g \in Gateways : gwType[g] = "FILE" => gw[g] # "shutdown"
DeniedChangesNothing == ~lastAllow => ~changed
=============================================================================
