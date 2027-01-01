use super::*;

fn db() -> Connection {
    let mut db = Connection::open_in_memory().unwrap();
    initialize(&mut db).unwrap();
    db
}
fn entry(n: i64) -> Reservation {
    Reservation {
        id: format!("id-{n}"),
        target: Target {
            region: "us-east-1".into(),
            stack_id: "stack".into(),
            instance_id: format!("i-{n}"),
        },
        owner_tag: "owner".into(),
        owner_ref: "ref".into(),
        state: State::Starting,
        deadline_ms: 1_234 + 1000 * n,
    }
}
fn state(db: &Connection, entry: &Reservation) -> String {
    db.query_row(
        "SELECT state FROM aws_ssm_sessions WHERE id=?",
        [entry.id()],
        |r| r.get(0),
    )
    .unwrap()
}

#[test]
fn committed_transitions_are_bound_to_the_same_incarnation() {
    let mut db = db();
    let mut first = entry(1);
    first.reserve(&mut db).unwrap();
    assert_eq!(state(&db, &first), "starting");
    first.transition(&mut db, Event::ChannelReady).unwrap();
    assert_eq!(state(&db, &first), "connected");
    let mut next = entry(2);
    next.target = first.target.clone();
    assert_eq!(next.reserve(&mut db), Err(Error::Occupied));
    next.target.stack_id = "new-stack".into();
    next.reserve(&mut db).unwrap();
    first.transition(&mut db, Event::ExitConfirmed).unwrap();
    assert_eq!(state(&db, &first), "terminated");
    assert_eq!(
        first.transition(&mut db, Event::ChannelReady),
        Err(Error::InvalidTransition)
    );
    initialize(&mut db).unwrap();
    assert_eq!(state(&db, &first), "terminated");
    assert_eq!(state(&db, &next), "failed");
    assert_eq!(
        next.transition(&mut db, Event::ChannelReady),
        Err(Error::NotAcknowledged)
    );
}

#[test]
fn refused_writes_and_altered_readbacks_never_advance_the_live_state() {
    let mut db = db();
    let mut session = entry(0);
    for trigger in [
        "BEFORE INSERT ON aws_ssm_sessions BEGIN SELECT RAISE(IGNORE); END",
        "AFTER INSERT ON aws_ssm_sessions BEGIN UPDATE aws_ssm_sessions SET owner_tag='peer'; END",
    ] {
        db.execute_batch(&format!("CREATE TRIGGER fault {trigger};"))
            .unwrap();
        assert_eq!(session.reserve(&mut db), Err(Error::NotAcknowledged));
        assert_eq!(
            db.query_row("SELECT count(*) FROM aws_ssm_sessions", [], |r| r
                .get::<_, i64>(0))
                .unwrap(),
            0
        );
        db.execute_batch("DROP TRIGGER fault").unwrap();
    }
    session.reserve(&mut db).unwrap();
    db.execute_batch("CREATE TRIGGER fault AFTER UPDATE ON aws_ssm_sessions BEGIN UPDATE aws_ssm_sessions SET instance_id='i-peer' WHERE id=NEW.id; END;").unwrap();
    assert_eq!(
        session.transition(&mut db, Event::ChannelReady),
        Err(Error::NotAcknowledged)
    );
    assert_eq!(state(&db, &session), "starting");
    assert_eq!(session.state(), State::Starting);
    assert_eq!(
        db.query_row("SELECT instance_id FROM aws_ssm_sessions", [], |r| r
            .get::<_, String>(0))
            .unwrap(),
        "i-0"
    );
    db.execute_batch("DROP TRIGGER fault").unwrap();
    session.transition(&mut db, Event::ChannelReady).unwrap();
    assert_eq!(
        session.transition(&mut db, Event::ChannelReady),
        Err(Error::InvalidTransition)
    );
    db.execute_batch("UPDATE aws_ssm_sessions SET expires=2")
        .unwrap();
    assert_eq!(
        session.transition(&mut db, Event::ExitConfirmed),
        Err(Error::NotAcknowledged)
    );
    assert_eq!(session.state(), State::Connected);
    assert_eq!(state(&db, &session), "connected");
    db.execute_batch("UPDATE aws_ssm_sessions SET expires=1")
        .unwrap();
    session.transition(&mut db, Event::ExitUnconfirmed).unwrap();
    assert_eq!(state(&db, &session), "failed");
}

#[test]
fn quota_reclaims_only_oldest_settled_row_and_rolls_back_on_busy_target() {
    let mut db = db();
    for i in 0..100 {
        entry(i).reserve(&mut db).unwrap();
    }
    let mut new = entry(100);
    assert_eq!(new.reserve(&mut db), Err(Error::Quota));
    for n in [4, 2] {
        entry(n)
            .transition(&mut db, Event::ExitUnconfirmed)
            .unwrap();
    }
    new.target = entry(0).target;
    assert_eq!(new.reserve(&mut db), Err(Error::Occupied));
    assert_eq!(state(&db, &entry(2)), "failed");
    new.target = entry(100).target;
    new.reserve(&mut db).unwrap();
    assert_eq!(state(&db, &entry(4)), "failed");
    assert_eq!(
        db.query_row(
            "SELECT count(*) FROM aws_ssm_sessions WHERE id='id-2'",
            [],
            |r| r.get::<_, i64>(0)
        )
        .unwrap(),
        0
    );
}
