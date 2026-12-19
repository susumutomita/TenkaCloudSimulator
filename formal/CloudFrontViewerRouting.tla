-------------------- MODULE CloudFrontViewerRouting --------------------
\* One loopback address, at reconciliation boundaries. A or B represents
\* an enabled S3-only distribution with a canonical, usable address.
VARIABLES enabled, inventory, listener, request, forwarded, carriesAuth
vars == <<enabled, inventory, listener, request, forwarded, carriesAuth>>
Ids == {"A", "B"}
Reports == Ids \cup {"absent", "invalid", "custom", "nonlocal"}
Requests == {"none", "GET", "HEAD", "write", "wrongHost", "signed"}

ClearRequest == /\ request' = "none"
                /\ forwarded' = "none"
                /\ carriesAuth' = FALSE
Init == /\ enabled \in BOOLEAN
        /\ inventory = "absent"
        /\ listener = "none"
        /\ request = "none"
        /\ forwarded = "none"
        /\ carriesAuth = FALSE

Refresh ==
    /\ UNCHANGED enabled
    /\ inventory' \in Reports
    /\ IF enabled /\ inventory' \in Ids
       THEN listener' \in {inventory', "none"}  \* busy port can fail to bind
       ELSE listener' = "none"
    /\ ClearRequest

Receive ==
    /\ listener \in Ids
    /\ UNCHANGED <<enabled, inventory, listener>>
    /\ request' \in Requests \ {"none"}
    /\ forwarded' = IF request' \in {"GET", "HEAD"} THEN listener ELSE "none"
    /\ carriesAuth' = FALSE

Stop ==
    /\ enabled' = FALSE
    /\ UNCHANGED inventory
    /\ listener' = "none"
    /\ ClearRequest

Next == Refresh \/ Receive \/ Stop
TypeOK == /\ enabled \in BOOLEAN /\ inventory \in Reports
          /\ listener \in Ids \cup {"none"} /\ request \in Requests
          /\ forwarded \in Ids \cup {"none"} /\ carriesAuth \in BOOLEAN
ExplicitOptIn == listener # "none" => enabled
CurrentInventory == listener # "none" => listener = inventory
ReadOnly == forwarded # "none" => request \in {"GET", "HEAD"}
ExactDistribution == forwarded # "none" => forwarded = listener
NoViewerCredentials == ~carriesAuth
=======================================================================
