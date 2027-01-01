use super::*;
use std::sync::{Arc, Mutex};
use std::{
    sync::{
        atomic::{AtomicBool, AtomicUsize, Ordering},
        mpsc,
    },
    time::Duration,
};
use tenka_sim_guest::qga::Context;

fn fixture() -> (Scope, Vec<Network>) {
    let scope = Scope {
        region: "us-east-1".into(),
        owner: "stack".into(),
        subnet: "sub".into(),
        groups: vec!["sg".into()],
    };
    let rows=[("assoc","SubnetRouteTableAssociation"),("attach","VPCGatewayAttachment"),("route","Route"),("sg","SecurityGroup"),("sub","Subnet"),("vpc","VPC")].into_iter().map(|(id,kind)|{
        let mut r=Network::default();
        r.id=id.into();r.kind=format!("AWS::EC2::{kind}");r.region=scope.region.clone();r.stack_id=scope.owner.clone();r.revision=1;
        match id{
            "vpc"=>r.cidr="10.0.0.0/16".into(),
            "sub"=>{r.cidr="10.0.1.0/24".into();r.public_ip=true;r.vpc_id="vpc".into();},
            "sg"=>{r.vpc_id="vpc".into();r.ingress=Some(vec![serde_json::json!({"Protocol":"tcp","FromPort":80,"ToPort":80,"CIDR":"0.0.0.0/0"}),serde_json::json!({"Protocol":"tcp","FromPort":8080,"ToPort":8081,"CIDR":"","Group":"internal"})]);},
            "assoc"=>{r.subnet_id="sub".into();r.route_table_id="table".into();},
            "attach"=>{r.vpc_id="vpc".into();r.gateway_id="igw".into();},
            "route"=>{r.route_table_id="table".into();r.gateway_id="igw".into();r.cidr="0.0.0.0/0".into();r.route_enabled=true;},
            _=>unreachable!(),
        }
        r
    }).collect();
    (scope, rows)
}

#[test]
fn public_private_and_stable_seal() {
    let (scope, mut rows) = fixture();
    let s = snapshot(&scope, &rows).unwrap();
    assert!(s.public_route);
    assert_eq!(s.gateway_ipv4, "10.0.1.1");
    assert_eq!(
        s.seal,
        "778e965d6e54533052d3eb516a6c3273fe933c51ae6a3871c52b0646ad96a122"
    );
    assert_eq!(s.seal, snapshot(&scope, &rows).unwrap().seal);
    let external = "203.0.113.9".parse().unwrap();
    assert!(s.allows_ingress(external, 80));
    for port in [0, 22, 8080, 70000] {
        assert!(!s.allows_ingress(external, port));
    }
    assert!(!s.allows_ingress("2001:db8::1".parse().unwrap(), 80));
    rows[2].route_enabled = false;
    let private = snapshot(&scope, &rows).unwrap();
    assert_ne!(s.seal, private.seal);
    assert!(!private.allows_ingress(external, 80));
    let mut src = PrivateSource {
        address: "10.0.2.7".parse().unwrap(),
        groups: vec!["internal".into()],
    };
    assert!(private.allows_private_ingress(&src, 8081));
    assert!(private.allows_private_ingress(&src, 80));
    src.address = external;
    assert!(!private.allows_private_ingress(&src, 8081));
}

#[test]
fn identity_cidr_and_group_bounds() {
    let (s, mut rows) = fixture();
    for groups in [
        vec![],
        vec!["sg".into(); 6],
        vec!["unknown".into()],
        vec!["sg".into(); 2],
        vec!["vpc".into()],
    ] {
        assert!(
            snapshot(
                &Scope {
                    groups,
                    ..s.clone()
                },
                &rows
            )
            .is_err()
        );
    }
    for (i, cidr) in [
        (4, "10.0.1.0/29"),
        (4, "fd00::/64"),
        (4, "10.1.1.0/24"),
        (5, "invalid"),
    ] {
        let old = std::mem::replace(&mut rows[i].cidr, cidr.into());
        assert!(snapshot(&s, &rows).is_err());
        rows[i].cidr = old;
    }
    rows[3].vpc_id = "other".into();
    assert!(snapshot(&s, &rows).is_err());
    rows[3].vpc_id = "vpc".into();
    rows[0].stack_id = "other".into();
    assert!(snapshot(&s, &rows).is_err());
    rows.pop();
    assert!(snapshot(&s, &rows).is_err());
}

fn setup() -> (Scope, Registry, Arc<Mutex<Vec<Network>>>) {
    let (s, rows) = fixture();
    let state = Arc::new(Mutex::new(rows));
    let store = state.clone();
    (
        s,
        Registry::new(move |_, scope| snapshot(scope, &store.lock().unwrap())),
        state,
    )
}

#[tokio::test]
async fn preseal_precedes_join_and_a_restored_policy_never_revives() {
    let (scope, registry, _) = setup();
    let actor = registry.actor(&scope.region, &scope.owner);
    let (stop, stopped) = mpsc::channel();
    let ctx = Context::default();
    let lease = actor
        .lease(&ctx, &scope.subnet, &scope.groups, false, move || {
            stop.send(()).unwrap()
        })
        .unwrap();
    let other = registry.actor(&scope.region, &scope.owner);
    let lease = Arc::new(lease);
    {
        let (start, started) = mpsc::channel();
        let (resume, paused) = mpsc::channel();
        let (done, joined) = mpsc::channel();
        let current = lease.clone();
        let context = ctx.clone();
        let job = move || {
            current.transact(&context, |_| {
                start.send(()).unwrap();
                paused.recv_timeout(Duration::from_secs(2))?;
                Ok(())
            })
        };
        let active = tokio::task::spawn_blocking(job);
        started.recv_timeout(Duration::from_secs(2)).unwrap();
        let mutation = tokio::task::spawn_blocking(move || {
            let _guard = other.begin_mutation(true).unwrap();
            done.send(()).unwrap();
        });
        stopped.recv_timeout(Duration::from_secs(2)).unwrap();
        assert!(joined.try_recv().is_err());
        resume.send(()).unwrap();
        active.await.unwrap().unwrap();
        joined.recv_timeout(Duration::from_secs(2)).unwrap();
        mutation.await.unwrap();
    }
    assert!(!lease.active());
    assert!(lease.transact::<()>(&ctx, |_| unreachable!()).is_err());
    lease.close();
    let fresh = actor
        .lease(&ctx, &scope.subnet, &scope.groups, false, || {})
        .unwrap();
    assert!(fresh.transact(&ctx, |_| Ok(())).is_ok());
    fresh.close();
}

#[tokio::test]
async fn fixed_policy_and_revoke_only_after_commit() {
    let (s, registry, store) = setup();
    let actor = registry.actor(&s.region, &s.owner);
    let ctx = Context::default();
    let seals = Arc::new(AtomicUsize::new(0));
    let count = seals.clone();
    let lease = actor
        .lease(&ctx, &s.subnet, &s.groups, true, move || {
            count.fetch_add(1, Ordering::SeqCst);
        })
        .unwrap();
    assert!(actor.begin_mutation(true).is_err());
    assert!(lease.active());
    let read = || lease.transact(&ctx, |s| Ok(s.ingress.len()));
    assert_eq!(read().unwrap(), 2);
    let cancel = Context::default();
    cancel.cancel();
    assert!(
        actor
            .revoke_ingress::<()>(&cancel, |_| unreachable!())
            .await
            .is_err()
    );
    actor
        .revoke_ingress(&ctx, |requests| {
            assert_eq!(requests, std::slice::from_ref(&s));
            let mut rows = store.lock().unwrap();
            rows[3].ingress.as_mut().unwrap().pop();
            rows[3].revision += 1;
            Ok(((), vec![snapshot(&s, &rows)?]))
        })
        .await
        .unwrap();
    assert_eq!(read().unwrap(), 1);
    assert!(actor.follow(&cancel, || unreachable!()).await.is_err());
    actor
        .follow(&ctx, || {
            let mut rows = store.lock().unwrap();
            rows[3].ingress.as_mut().unwrap().pop();
            rows[3].revision += 1;
        })
        .await
        .unwrap();
    assert_eq!(read().unwrap(), 0);
    assert!(
        actor
            .revoke_ingress::<()>(&ctx, |_| {
                store.lock().unwrap()[3].revision += 1;
                Err("uncertain commit".into())
            })
            .await
            .is_err()
    );
    assert!(read().is_err());
    assert_eq!(seals.load(Ordering::SeqCst), 0);
    drop(actor.begin_mutation(false).unwrap());
    lease.close();
    assert_eq!(seals.load(Ordering::SeqCst), 1);
}

#[test]
fn isolated_requires_no_store() {
    let registry = Registry::new(|_, _| unreachable!());
    let actor = registry.actor("r", "shell");
    let stop = Arc::new(AtomicBool::new(false));
    let sealed = stop.clone();
    let lease = actor.isolated(move || sealed.store(true, Ordering::SeqCst));
    lease
        .transact(&Context::default(), |s| {
            assert_eq!(s.gateway_ipv4, "10.130.0.1");
            assert_eq!(s.subnet_cidr, "10.130.0.0/24");
            assert!(!s.public_route && s.ingress.is_empty());
            Ok(())
        })
        .unwrap();
    lease.close();
    assert!(stop.load(Ordering::SeqCst));
}

#[tokio::test]
async fn cancelling_a_queued_revoke_does_not_block_later_frames() {
    let (s, registry, _) = setup();
    let actor = registry.actor(&s.region, &s.owner);
    let ctx = Context::default();
    let lease = actor
        .lease(&ctx, &s.subnet, &s.groups, true, || {})
        .unwrap();
    let parked = Context::default();
    let ready = parked.clone();
    let (resume, paused) = mpsc::channel();
    let lease = Arc::new(lease);
    let current = lease.clone();
    let active = tokio::task::spawn_blocking(move || {
        current.transact(&Context::default(), |_| {
            ready.cancel();
            paused.recv_timeout(Duration::from_secs(2))?;
            Ok(())
        })
    });
    parked.cancelled().await;
    let cancelled = Context::default();
    let wait = actor.revoke_ingress::<()>(&cancelled, |_| unreachable!());
    tokio::pin!(wait);
    tokio::select! {
        biased;
        _=&mut wait=>panic!("writer entered before join"),
        _=std::future::ready(())=>cancelled.cancel(),
    }
    assert_eq!(wait.await.unwrap_err().to_string(), "context canceled");
    resume.send(()).unwrap();
    active.await.unwrap().unwrap();
    lease.transact(&ctx, |_| Ok(())).unwrap();
}
#[test]
fn membership_requires_same_registry_and_exact_topology() {
    let (s, registry, _) = setup();
    let actor = registry.actor(&s.region, &s.owner);
    let ctx = Context::default();
    let lease = actor
        .lease(&ctx, &s.subnet, &s.groups, true, || {})
        .unwrap();
    assert!(registry.owns(&lease, &s.region, &s.owner));
    assert!(!registry.owns(&lease, "other", &s.owner));
    assert!(!registry.owns(&lease, &s.region, "other"));
    assert!(!setup().1.owns(&lease, &s.region, &s.owner));
    lease
        .transact(&ctx, |current| {
            assert!(lease.matches_membership(current));
            let mut other = current.clone();
            other.vpc_id.push('x');
            assert!(!lease.matches_membership(&other));
            other = current.clone();
            other.subnet_id.push('x');
            assert!(!lease.matches_membership(&other));
            other = current.clone();
            other.seal.push('x');
            assert!(!lease.matches_membership(&other));
            Ok(())
        })
        .unwrap();
}

#[test]
fn sqlite_lease_reads_fresh_owned_rows_and_releases_the_connection() -> Result<()> {
    let (scope, rows) = fixture();
    let db = Arc::new(Mutex::new(rusqlite::Connection::open_in_memory()?));
    {
        let mut conn = db.lock().unwrap();
        conn.execute_batch("CREATE TABLE aws_ec2_network_resources(region TEXT,id TEXT,kind TEXT,stack_id TEXT,revision INTEGER,document TEXT,PRIMARY KEY(region,id))")?;
        let tx = conn.transaction()?;
        for row in &rows {
            super::super::store::write(&tx, row, true).unwrap();
        }
        tx.commit()?;
    }
    let registry = Registry::sqlite(db.clone());
    let actor = registry.actor(&scope.region, &scope.owner);
    let ctx = Context::default();
    let lease = actor.lease(&ctx, &scope.subnet, &scope.groups, true, || {})?;
    lease.transact(&ctx, |value| {
        assert!(db.try_lock().is_ok());
        assert_eq!(value.seal, snapshot(&scope, &rows)?.seal);
        Ok(())
    })?;
    db.lock().unwrap().execute(
        "UPDATE aws_ec2_network_resources SET revision=revision+1 WHERE id='sg'",
        [],
    )?;
    assert!(
        lease
            .transact(&ctx, |_| -> Result<()> {
                panic!("stale revision accepted")
            })
            .is_err()
    );
    Ok(())
}

// Go buildPublicTopology at 0044818b. First twelve lines are unchanged
// SQLite documents, followed by the snapshot, ingress results and errors.
#[test]
fn go_topology_snapshot_and_persisted_documents() -> Result<()> {
    use super::super::store;
    let mut lines = include_str!("topology.jsonl").lines();
    let db = Arc::new(Mutex::new(rusqlite::Connection::open_in_memory()?));
    let raw = lines.by_ref().take(12).collect::<Vec<_>>();
    {
        let mut conn = db.lock().unwrap();
        conn.execute_batch("CREATE TABLE aws_ec2_network_resources(region TEXT,id TEXT,kind TEXT,stack_id TEXT,revision INTEGER,document TEXT,PRIMARY KEY(region,id))")?;
        let tx = conn.transaction()?;
        for doc in &raw {
            let row = serde_json::from_str::<Network>(doc)?;
            store::write(&tx, &row, true).unwrap();
        }
        tx.commit()?;
    }
    let mut scope = Scope {
        region: "us-east-1".into(),
        owner: "stack-a".into(),
        subnet: "subnet-a".into(),
        groups: vec!["sg-a".into()],
    };
    let ctx = Context::default();
    let s = database::read(&db, &ctx, &scope)?;
    assert_eq!(serde_json::to_string(&s)?, lines.next().unwrap());
    let mut flags = Vec::new();
    for address in ["198.51.100.4", "10.0.1.4", "::1"] {
        for port in [0, 22, 80, 443, 65535, 65536] {
            flags.push(s.allows_ingress(address.parse()?, port));
        }
    }
    assert_eq!(serde_json::to_string(&flags)?, lines.next().unwrap());
    for groups in [vec!["sg-b"], vec!["sg-a", "sg-a"], vec![], vec!["missing"]] {
        scope.groups = groups.into_iter().map(String::from).collect();
        let e = database::read(&db, &ctx, &scope).unwrap_err();
        assert_eq!(
            serde_json::to_string(&e.to_string())?,
            lines.next().unwrap()
        );
    }
    assert_eq!(lines.next(), None);
    let persisted = db
        .lock()
        .unwrap()
        .prepare("SELECT document FROM aws_ec2_network_resources ORDER BY id")?
        .query_map([], |r| r.get::<_, String>(0))?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    assert_eq!(persisted, raw);
    Ok(())
}
