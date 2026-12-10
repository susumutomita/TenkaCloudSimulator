------------------------- MODULE GlacierArchiveJobs -------------------------
EXTENDS Naturals
VARIABLES vault, archives, written, inventoried, listed, jobs, now, peer,
          op, arg, accepted, existed, clean, held, same, jobsSame, shown, seen
vars == <<vault,archives,written,inventoried,listed,jobs,now,peer,
          op,arg,accepted,existed,clean,held,same,jobsSame,shown,seen>>
Archives == {1, 2}
\* One job of each type at a time; a job is named by its type.
Jobs == {"archive", "inventory"}
Delay == 1
Held == 1
MaxTime == 2
Free == [kind |-> "free", content |-> {}, ready |-> 0]
NoOutput == [given |-> FALSE, content |-> {}]
NoRead == [permit |-> FALSE, kind |-> "free", ready |-> 0, at |-> 0]
PeerBaseline == [vault |-> TRUE, archives |-> {1}, jobs |-> 1]
Core == [vault |-> vault, archives |-> archives, written |-> written,
         inventoried |-> inventoried, listed |-> listed, jobs |-> jobs]
\* A job exists from its initiation until its output is no longer held.
Live(j) == jobs[j].kind # "free" /\ now < jobs[j].ready + Held
\* Writes that take a job or an archive first drop the jobs that expired.
Kept == [j \in Jobs |-> IF Live(j) THEN jobs[j] ELSE Free]

Init == /\ vault = FALSE /\ archives = {} /\ written = FALSE /\ inventoried = FALSE /\ listed = {}
        /\ jobs = [j \in Jobs |-> Free] /\ now = 0 /\ peer = PeerBaseline
        /\ op = "none" /\ arg = 0 /\ accepted = FALSE /\ shown = NoOutput /\ seen = NoRead
        /\ existed = FALSE /\ clean = TRUE /\ held = FALSE /\ same = TRUE /\ jobsSame = TRUE

\* What the request named and found before it ran: the operation, its archive
\* or job, the answer it was given, and the vault as it was.
Step(name, value, said) ==
  /\ op' = name /\ arg' = value /\ accepted' = said
  /\ existed' = vault /\ clean' = (archives = {} /\ ~written) /\ held' = (value \in archives)
  /\ UNCHANGED <<now, peer>>
\* What the request changed, read from the state it left behind.
Frame == same' = (Core' = Core) /\ jobsSame' = (jobs' = jobs)
Quiet == shown' = NoOutput /\ seen' = NoRead

CreateVault(allowed, durable) ==
  LET made == allowed /\ durable
      madeSaid == durable /\ allowed
  IN /\ Step("createVault", 0, madeSaid)
     /\ vault' = IF made THEN TRUE ELSE vault
     /\ UNCHANGED <<archives, written, inventoried, listed, jobs>>
     /\ Quiet /\ Frame

\* valid stands for every request rule: the tree hash, the linear hash, the
\* description, the size and the simulator storage limits.
Upload(a, allowed, valid, durable) ==
  LET stored == allowed /\ valid /\ durable /\ vault
      uploadSaid == vault /\ allowed /\ valid /\ durable
  IN /\ a \notin archives
     /\ Step("upload", a, uploadSaid)
     /\ archives' = IF stored THEN archives \cup {a} ELSE archives
     /\ written' = IF stored THEN TRUE ELSE written
     /\ jobs' = IF stored THEN Kept ELSE jobs
     /\ UNCHANGED <<vault, inventoried, listed>>
     /\ Quiet /\ Frame

\* Deleting an archive that is not in the vault succeeds and writes nothing.
DeleteArchive(a, allowed, durable) ==
  LET removed == allowed /\ durable /\ vault
      removeSaid == vault /\ allowed /\ durable
  IN /\ Step("deleteArchive", a, removeSaid)
     /\ archives' = IF removed THEN archives \ {a} ELSE archives
     /\ written' = IF removed /\ a \in archives THEN TRUE ELSE written
     /\ UNCHANGED <<vault, inventoried, listed, jobs>>
     /\ Quiet /\ Frame

\* An archive retrieval copies its archive, and an inventory retrieval takes
\* the vault inventory, when the job is initiated. valid stands for the job
\* parameters, the retrieval policy and the simulator limits.
Initiate(kind, a, allowed, valid, durable) ==
  LET started == allowed /\ valid /\ durable /\ vault /\ (kind = "inventory" \/ a \in archives)
      startSaid == vault /\ allowed /\ valid /\ durable /\ (a \in archives \/ kind = "inventory")
      content == IF kind = "archive" THEN {a} ELSE archives
  IN /\ ~Live(kind)
     /\ Step(IF kind = "archive" THEN "retrieve" ELSE "takeInventory", a, startSaid)
     /\ jobs' = IF started THEN [Kept EXCEPT ![kind] = [kind |-> kind, content |-> content, ready |-> now + Delay]]
                ELSE jobs
     /\ listed' = IF started /\ kind = "inventory" THEN archives ELSE listed
     /\ inventoried' = IF started /\ kind = "inventory" THEN TRUE ELSE inventoried
     /\ written' = IF started /\ kind = "inventory" THEN FALSE ELSE written
     /\ UNCHANGED <<vault, archives>>
     /\ Quiet /\ Frame

Read(j, allowed) ==
  LET job == jobs[j]
      readable == allowed /\ job.kind # "free" /\ job.ready <= now /\ now < job.ready + Held
  IN /\ shown' = [given |-> readable, content |-> IF readable THEN job.content ELSE {}]
     /\ seen' = [permit |-> allowed, kind |-> job.kind, ready |-> job.ready, at |-> now]
     /\ Step("read", 0, readable)
     /\ UNCHANGED <<vault, archives, written, inventoried, listed, jobs>>
     /\ Frame

\* The vault is deleted only when its last inventory shows no archive and
\* nothing was written since; its jobs go with it.
DeleteVault(allowed, durable) ==
  LET dropped == allowed /\ durable /\ vault /\ archives = {} /\ ~written
      dropSaid == vault /\ allowed /\ durable /\ archives = {} /\ ~written
  IN /\ Step("deleteVault", 0, dropSaid)
     /\ vault' = IF dropped THEN FALSE ELSE vault
     /\ jobs' = IF dropped THEN [j \in Jobs |-> Free] ELSE jobs
     /\ inventoried' = IF dropped THEN FALSE ELSE inventoried
     /\ listed' = IF dropped THEN {} ELSE listed
     /\ UNCHANGED <<archives, written>>
     /\ Quiet /\ Frame

Tick == /\ now < MaxTime /\ now' = now + 1
        /\ UNCHANGED <<vault,archives,written,inventoried,listed,jobs,peer,
                       op,arg,accepted,existed,clean,held,same,jobsSame,shown,seen>>

\* A request has at most one cause of refusal.
OneCause(p, v, d) == (p /\ v) \/ (p /\ d) \/ (v /\ d)
Next == \/ (\E p, d \in BOOLEAN : (p \/ d) /\ (CreateVault(p, d) \/ DeleteVault(p, d)))
        \/ (\E a \in Archives, p, v, d \in BOOLEAN : OneCause(p, v, d) /\ Upload(a, p, v, d))
        \/ (\E a \in Archives, p, d \in BOOLEAN : (p \/ d) /\ DeleteArchive(a, p, d))
        \/ (\E a \in Archives, p, v, d \in BOOLEAN : OneCause(p, v, d) /\ Initiate("archive", a, p, v, d))
        \/ (\E p, v, d \in BOOLEAN : OneCause(p, v, d) /\ Initiate("inventory", 0, p, v, d))
        \/ (\E j \in Jobs, p \in BOOLEAN : Read(j, p))
        \/ Tick \/ UNCHANGED vars

JobRecord == [kind : {"free", "archive", "inventory"}, content : SUBSET Archives, ready : 0..(MaxTime + Delay)]
TypeOK == /\ vault \in BOOLEAN /\ written \in BOOLEAN /\ inventoried \in BOOLEAN /\ accepted \in BOOLEAN
          /\ archives \subseteq Archives /\ listed \subseteq Archives /\ now \in 0..MaxTime
          /\ jobs \in [Jobs -> JobRecord] /\ shown \in [given : BOOLEAN, content : SUBSET Archives]
          /\ existed \in BOOLEAN /\ clean \in BOOLEAN /\ held \in BOOLEAN /\ same \in BOOLEAN /\ jobsSame \in BOOLEAN
\* A denied, invalid or failed request stores, removes and starts nothing.
RefusalFrame == ~accepted => same
\* Output is given only to a permitted caller for a job that completed and is still held.
OutputOnlyFromHeldJob == shown.given =>
  seen.permit /\ seen.kind # "free" /\ seen.ready <= seen.at /\ seen.at < seen.ready + Held
\* A vault is never deleted while it holds an archive or was written since its last inventory.
PopulatedVaultKept == (op = "deleteVault" /\ accepted) => clean
RetrievalNeedsArchive == (op = "retrieve" /\ accepted) => held
\* A job keeps the copy it took: deleting the archive changes no job.
JobsKeepTheirCopy == op = "deleteArchive" => jobsSame
\* Creating a vault that exists changes nothing.
IdempotentCreate == (op = "createVault" /\ existed) => same
\* Unless the vault was written since, the last inventory lists exactly its archives.
InventoryCurrent == ~written => (IF inventoried THEN listed = archives ELSE archives = {})
\* A deleted vault leaves no archive, job or inventory behind.
DeletedVaultIsEmpty == ~vault =>
  archives = {} /\ ~written /\ ~inventoried /\ listed = {} /\ jobs = [j \in Jobs |-> Free]
PeerFrame == peer = PeerBaseline
=============================================================================
