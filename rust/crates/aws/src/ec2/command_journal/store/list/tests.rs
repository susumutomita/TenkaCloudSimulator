use super::*;
use crate::ec2::command_journal::tests::fixture;
use std::sync::atomic::{AtomicU64, Ordering};
use tenka_sim_core::Task;

#[derive(Default)]
struct Clock {
    now: i64,
    counter: AtomicU64,
}
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        self.now
    }
    fn random(&self, out: &mut [u8]) -> Result<(), String> {
        let prefix = self.counter.fetch_add(1, Ordering::Relaxed).to_be_bytes();
        out[..8].copy_from_slice(&prefix);
        Ok(())
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn sleep(&self, _: Duration) -> Task {
        unreachable!()
    }
    fn spawn(&self, _: Task) {
        unreachable!()
    }
    fn log(&self, _: &str) {}
}
struct Offline;
impl DurableBackend for Offline {
    type Error = anyhow::Error;
    async fn dispatch(&self, _: &Context, _: &Intent) -> Result<()> {
        unreachable!()
    }
    async fn observe(&self, _: &Context, _: &Intent) -> Result<Observed> {
        unreachable!()
    }
}
const FILTER: Filter<'static> = Filter {
    invoked_after: "1970-01-01T00:00:00.042Z",
    max_results: 1,
    next_token: "",
};

fn insert(s: &Store<Offline>, host: &Clock, c: &Command) -> Result<String> {
    let record = prepare(
        host,
        c.authority.clone(),
        c.request.clone(),
        vec![c.targets[0].lease.clone()],
    )?;
    let conn = s.db.lock().unwrap();
    conn.execute(
        "INSERT INTO aws_ssm_commands VALUES(?,?)",
        params![record.command_id, lease::canonical(&record)?],
    )?;
    conn.execute(
        "INSERT INTO aws_ssm_command_tokens VALUES(?,?)",
        params![record.targets[0].intent.token, record.command_id],
    )?;
    Ok(record.command_id)
}

fn setup() -> Result<(Store<Offline>, Clock, Context, Command)> {
    let (db, ctx, c) = fixture();
    let s = Store::new(db, Arc::new(Offline))?;
    s.initialize_native()?;
    let clock = Clock {
        now: 42,
        ..Clock::default()
    };
    Ok((s, clock, ctx, c))
}

#[test]
fn separate_deployment_and_role_scopes_survive_restart() -> Result<()> {
    let (s, host, ctx, c) = setup()?;
    let first = insert(&s, &host, &c)?;
    let mut other = c.clone();
    other.authority.deployment = "peer".into();
    other.targets[0].lease.owner.deployment = "peer".into();
    let peer = insert(&s, &host, &other)?;
    let second = insert(&s, &host, &c)?;
    other.authority.principal = "other".into();
    insert(&s, &host, &other)?;
    let a = &c.authority;
    let (entries, token) = s.list(&ctx, &host, a, FILTER)?;
    assert_eq!(entries[0].command_id, first);
    let (items, native) = s.native_list(&ctx, &host, &a.principal, &a.region, FILTER)?;
    assert_eq!(items[0].command_id, first);
    let reopened = Store::new(s.db.clone(), Arc::new(Offline))?;
    reopened.initialize_native()?;
    insert(&reopened, &host, &c)?;
    let same_instant = "1970-01-01T00:00:00.042999Z";
    let query = Filter {
        next_token: &token,
        invoked_after: same_instant,
        ..FILTER
    };
    let (entries, last) = reopened.list(&ctx, &host, a, query)?;
    assert_eq!(entries[0].command_id, second);
    assert!(last.is_empty());
    assert!(reopened.list(&ctx, &host, &other.authority, query).is_err());
    assert!(
        reopened
            .native_list(&ctx, &host, &a.principal, &a.region, query)
            .is_err()
    );
    let next = Filter {
        next_token: &native,
        ..FILTER
    };
    let list = |filter| reopened.native_list(&ctx, &host, &a.principal, &a.region, filter);
    assert!(
        list(Filter {
            invoked_after: same_instant,
            ..next
        })
        .is_err()
    );
    assert!(
        list(Filter {
            max_results: 2,
            ..next
        })
        .is_err()
    );
    assert!(
        reopened
            .native_list(&ctx, &host, "other", &a.region, next)
            .is_err()
    );
    let (entries, rest) = list(next)?;
    assert_eq!(entries[0].command_id, peer);
    let (entries, last) = list(Filter {
        next_token: &rest,
        ..FILTER
    })?;
    assert_eq!(entries[0].command_id, second);
    assert!(last.is_empty());
    reopened.db.lock().unwrap().execute(
        "DELETE FROM aws_ssm_command_tokens WHERE command_id=?",
        [peer],
    )?;
    assert!(list(next).is_err());
    Ok(())
}

#[test]
fn expiry_quota_and_cursor_syntax_are_enforced() -> Result<()> {
    let (s, mut host, ctx, c) = setup()?;
    insert(&s, &host, &c)?;
    insert(&s, &host, &c)?;
    let a = &c.authority;
    for native in [false, true] {
        let list = |h: &Clock, f: Filter<'_>| {
            if native {
                s.native_list(&ctx, h, &a.principal, &a.region, f)
            } else {
                s.list(&ctx, h, a, f)
            }
        };
        let mut token = String::new();
        for _ in 0..16 {
            token = list(&host, FILTER)?.1;
        }
        assert!(list(&host, FILTER).is_err());
        for bad in [".01", ".+1", ".0", ".128", ".1.", ".2"] {
            let changed = format!("{}{bad}", token.split_once('.').unwrap().0);
            assert!(
                list(
                    &host,
                    Filter {
                        next_token: &changed,
                        ..FILTER
                    }
                )
                .is_err()
            );
        }
        let page = Filter {
            next_token: &token,
            ..FILTER
        };
        host.now += 599_999;
        assert!(list(&host, page)?.1.is_empty());
        host.now += 1;
        assert!(list(&host, page).is_err());
        assert!(!list(&host, FILTER)?.1.is_empty());
    }
    Ok(())
}

#[test]
fn validate_every_summary_and_verify_page_acknowledgement() -> Result<()> {
    let (s, host, ctx, c) = setup()?;
    insert(&s, &host, &c)?;
    insert(&s, &host, &c)?;
    let a = &c.authority;
    for (table, native) in [
        ("aws_ssm_command_pages", false),
        ("aws_ssm_native_command_pages", true),
    ] {
        let list = |f| {
            if native {
                s.native_list(&ctx, &host, &a.principal, &a.region, f)
            } else {
                s.list(&ctx, &host, a, f)
            }
        };
        let token = list(FILTER)?.1;
        s.db.lock().unwrap().execute(
            &format!("UPDATE {table} SET record=json_set(record,'$.Commands[0].RequestedAt',1)"),
            [],
        )?;
        assert!(
            list(Filter {
                next_token: &token,
                ..FILTER
            })
            .is_err()
        );
        s.db.lock().unwrap().execute_batch(&format!("CREATE TRIGGER discard_{table} AFTER INSERT ON {table} BEGIN DELETE FROM {table} WHERE token=new.token; END;"))?;
        assert!(list(FILTER).is_err());
    }
    Ok(())
}

#[test]
fn preliminary_scope_check_skips_foreign_rows_only_after_go_type_checks() -> Result<()> {
    let (s, host, ctx, c) = setup()?;
    let a = &c.authority;
    insert(&s, &host, &c)?;
    let check = || -> Result<()> {
        assert_eq!(s.list(&ctx, &host, a, FILTER)?.0.len(), 1);
        assert_eq!(
            s.native_list(&ctx, &host, &a.principal, &a.region, FILTER)?
                .0
                .len(),
            1
        );
        Ok(())
    };
    let put = |raw: &str| {
        s.db.lock().unwrap().execute(
            "INSERT OR REPLACE INTO aws_ssm_commands VALUES('foreign',?)",
            [raw],
        )
    };
    for raw in [
        "null",
        "{}",
        r#"{"Authority":{"Principal":"other"}}"#,
        r#"{"Authority":null,"Targets":[null,{"Observation":{"State":"FutureState"}}]}"#,
        r#"{"Request":{"Parameters":{"future":[null,"test"]}},"Unknown":false}"#,
        r#"{"Authority":{"Account":"000000000000","Principal":"local","Region":"r","Deployment":"stack"},"AUTHORITY":{"Principal":"other"}}"#,
    ] {
        put(raw)?;
        check()?;
    }
    for bad in [
        "[]",
        r#"{"requestedat":"42"}"#,
        r#"{"Authority":{"Account":1}}"#,
        r#"{"Targets":[{"Lease":{"Intent":{"Operation":-1}}}]}"#,
        r#"{"Request":{"Parameters":{"future":[1]}}}"#,
        r#"{"Targets":[{"Observation":{"OutputTruncated":1}}]}"#,
        r#"{"RequestedAt":false,"RequestedAt":42}"#,
        r#"{"Authority":{"account":"000000000000","principal":"local"},"authority":{"region":"r","deployment":"stack"}}"#,
    ] {
        put(bad)?;
        assert!(s.list(&ctx, &host, a, FILTER).is_err(), "{bad}");
        assert!(
            s.native_list(&ctx, &host, &a.principal, &a.region, FILTER)
                .is_err(),
            "{bad}"
        );
    }
    Ok(())
}

#[test]
fn page_not_found_precedes_alignment_check() -> Result<()> {
    let (s, host, ctx, c) = setup()?;
    let a = &c.authority;
    let missing = format!("{}.1", "a".repeat(64));
    let query = Filter {
        max_results: 2,
        next_token: &missing,
        ..FILTER
    };
    for result in [
        s.list(&ctx, &host, a, query),
        s.native_list(&ctx, &host, &a.principal, &a.region, query),
    ] {
        let err = result.err().unwrap();
        assert!(matches!(
            err.downcast_ref(),
            Some(rusqlite::Error::QueryReturnedNoRows)
        ));
    }
    Ok(())
}
