# Listener source-specific lifecycle abstraction

Scope listener.go only. Initial state has no listener; Create reserves one
logical stack/worker unit alongside one fixed external reservation. Successful
constructor setup is abstracted. Constructor failure rollback, GOMAXPROCS
changes, global mutex races and arbitrary peer configuration are not proved.

Inject gives a source port to a new attempt when its SYN arrives and the port is
free. The first sequence number of an attempt is called 1; a changed SYN has another
one. A repeated SYN of an attempt that has not gone on passes. Data requires a known
attempt and seals it. Every other well-formed frame is dropped without an effect, and
so is a frame beyond the budget of the window. Only invalid flags/payload/tuple/parser
outcomes and an oversized frame cancel admission. Input and output share counters;
charged malformed attempts do not refund quota. NextWindow empties them at any time.
Source tuple/parser behavior is supplied by bounded abstract event classes, not gVisor
or byte proof.

`tcp` holds the ports of which the stack still has an endpoint, or of which it may be
about to have one after a SYN. TCPRelease is any reason to let go: a failed handshake,
a reset by the peer or the end of a close. A port is held by `tcp` or by a connection
whose Close has not returned (`open`). A held attempt that nobody closed is a session,
and there is one at a time. Forget is the port table making room; the implementation
does so only when its 256 entries are used.

Two modeled Accept invocations use distinct call IDs. At most one is pending inside
the stack, but a failed raw return clears accepting before raw deadline/Close cleanup
and WaitGroup.Done. Hence multiple cleanup debts can coexist even though only one
pending Accept is allowed. A successful Accept publishes an owned wrapper only while
active, for a held port of a known attempt that is neither open nor closed, and with a
free connection slot; it seals that attempt. A connection without such an attempt is
closed, and the same call waits for the next one (`again`), because an error would end
the service. The stack's TCP uniqueness and remote-IP semantics are not inferred from
the wrapper's port-only check.

A connection leaves the ownership map when its raw Close returned, with or without an
error; its port stays with `tcp`. Closed flag, timer reset call and raw Close return are
separate transitions. Both successful and erroneous raw Close returns complete the
join; neither proves physical cleanup. Listener Close first closes admission, then
completes shutdown, waits for all owned connections and Accept debts, destroys stack
workers, and only then returns its own reservation. The external reservation is never
reset. No reader WaitGroup is invented: ReadFrame's cancellation/check behavior is
abstracted by Output, not modeled as a separately joined reader.

Time advances once across fixed expiry; traffic never renews it. After admission ended,
time and TCPRelease no longer matter and stand still. Deadline requests0/1/2 represent
zero/at-expiry/beyond-expiry and clamp to fixed1. Actual capacities8sessions/256ports/
8stacks/32workers/24576frames/24MiB are reduced to one session and connection,two ports,
two call IDs,two frames/three units. This bounded instance is not a capacity-scaling or
Go scheduling refinement, and it proves no progress: that a dropped SYN is repeated and
later admitted is TCP's part.

Native correspondence: TestListenerMemoryConnectionsAndOwnedCleanup,
TestListenerRejectsMalformedTuplesAndPortChurn,
TestListenerAttemptAndAggregateBounds,
TestListenerGivesPortsBack,
TestListenerConfigurationSharedCapacityAndExpiry,
TestListenerCloseRacesAcceptedIOAndDeadlines,
TestListenerPendingReadCancellationAndAcceptCloseRace,
TestListenerCumulativeWireBudgetsIncludeOutput.


The timer witness means SetDeadline(zero) was invoked and returned, not that
the deadline was successfully cleared: the implementation intentionally ignores
that call's error. Close-return errors likewise establish join completion only.
Neither ghost state certifies gVisor/physical resource cleanup.


Successful Accept also has a registration-to-WaitGroup.Done gap: the wrapper
is inserted under owner.mu, then the lock is released before Done and return.
The model retains a registered call debt until AcceptComplete. Close may close
the registered wrapper during that gap; no claim is made that the eventual
caller return itself occurs before expiry/Close. The active check protects
registration, not an atomic user-visible return. Nil-raw failures and detailed
caller-context cancellation interleavings are omitted representative cases.

Deadline models the value passed to a completed setter call, not successful
application to gonet. The source returns that setter's error. An in-flight
setter holding owner.mu and its interaction with Close is not refined by this
atomic transition; native race tests remain required.


Focused verification: an unseeded finite baseline of 175401 distinct states and 36
semantic controls pass. Monotone independent safety monitors retain admission
violations without storing irrelevant last-event history. SpecOwned derives whose a
port is from the connections, not from the port table; controls mutate the modeled
implementation transitions, not these witnesses. Dropping an owner or accepting data
of an unknown port violates AttemptRetention before NoLateAdmission, so the controls
name that earlier breach. This remains finite model evidence, not full repository
acceptance or a proof of concrete gVisor implementation/physical cleanup.
