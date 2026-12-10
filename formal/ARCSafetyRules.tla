------------------------------ MODULE ARCSafetyRules ------------------------------
EXTENDS Naturals
VARIABLES phase, st, prior, target, val, ov, now, stamp, prevStamp, real, prevReal, applied
vars == <<phase,st,prior,target,val,ov,now,stamp,prevStamp,real,prevReal,applied>>
Wait == 2  \* stamp 0 means no governed change yet; time starts at 1
Ctl == {"a","b","g"}
Init == /\ phase="ready" /\ st \in [Ctl -> {"On","Off"}] /\ prior=st /\ target="g" /\ val="Off"
        /\ ov={} /\ now=1 /\ stamp=0 /\ prevStamp=0 /\ real=0 /\ prevReal=0 /\ applied=FALSE

Request(t,v,o,dt) ==
  LET after == [st EXCEPT ![t]=v]
      at == now+dt
      governed == t # "g"
      assertionOk == after["a"]="On" \/ after["b"]="On"
      gateOk == st["g"]="On"
      waitOk == stamp=0 \/ at >= stamp+Wait
      ok == ~governed \/ ( ("assertion" \in o \/ (assertionOk /\ waitOk))
                           /\ ("gating" \in o \/ (gateOk /\ waitOk)) )
  IN /\ phase="ready" /\ at <= 5 /\ phase'="done" /\ now'=at
     /\ prior'=st /\ target'=t /\ val'=v /\ ov'=o /\ applied'=ok /\ prevStamp'=stamp /\ prevReal'=real
     /\ st'=IF ok THEN after ELSE st
     /\ stamp'=IF ok /\ governed /\ st[t]#v THEN at ELSE stamp
     /\ real'=IF ok /\ governed /\ st[t]#v THEN at ELSE real

Reopen == /\ phase="done" /\ phase'="ready" /\ prior'=st
          /\ UNCHANGED <<st,target,val,ov,now,stamp,prevStamp,real,prevReal,applied>>
Next == (\E t \in Ctl, v \in {"On","Off"}, o \in SUBSET {"assertion","gating"}, dt \in 0..2 :
            Request(t,v,o,dt)) \/ Reopen \/ UNCHANGED vars

TypeOK == /\ phase \in {"ready","done"} /\ st \in [Ctl -> {"On","Off"}]
          /\ stamp \in 0..5 /\ real \in 0..5 /\ applied \in BOOLEAN /\ now \in 1..5
RefusedFrame == (phase="done" /\ ~applied) => st=prior
AtomicApply == (phase="done" /\ applied) => st=[prior EXCEPT ![target]=val]
AssertionGuard == (phase="done" /\ applied /\ target#"g" /\ ~("assertion" \in ov))
                    => (st["a"]="On" \/ st["b"]="On")
GateGuard == (phase="done" /\ applied /\ target#"g" /\ ~("gating" \in ov)) => prior["g"]="On"
WaitGuard == (phase="done" /\ applied /\ target#"g" /\ ov # {"assertion","gating"})
               => (prevReal=0 \/ now >= prevReal+Wait)
=============================================================================
