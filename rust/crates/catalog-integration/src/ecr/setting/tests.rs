use super::*;
use tenka_sim_aws_catalog::ecr::{KIND, MODEL};

fn target(name: &str) -> Target {
    Target {
        region: "us-east-1".into(),
        registry: ACCOUNT.into(),
        name: name.into(),
        arn: rules::arn("us-east-1", ACCOUNT, name),
    }
}

fn create(db: &mut Connection, name: &str, mode: &str) {
    let tx = db.transaction().unwrap();
    let arn = target(name).arn;
    let mut row = Row {
        service: MODEL.into(),
        kind: KIND.into(),
        id: name.into(),
        name: name.into(),
        region: "us-east-1".into(),
        arn: arn.clone(),
        generation: 1,
        seq: write::next_seq(&tx).unwrap(),
        ..Row::default()
    };
    for (key, value) in [
        ("repositoryName", name),
        ("repositoryArn", &arn),
        ("registryId", ACCOUNT),
        (MODE, mode),
    ] {
        row.document.insert(key.into(), Raw::String(value.into()));
    }
    write::insert_row(&tx, &row).unwrap();
    tx.commit().unwrap();
}

#[test]
fn saving_needs_the_revision_of_the_repository_as_it_is_now() {
    let mut db = Connection::open_in_memory().unwrap();
    db.execute_batch(include_str!("../../../../../generated/schema/default.sql"))
        .unwrap();
    db.execute("INSERT INTO aws_catalog_sequence VALUES(1,1)", [])
        .unwrap();
    create(&mut db, "team/app", "MUTABLE");
    create(&mut db, "filtered", "IMMUTABLE_WITH_EXCLUSION");
    let (editor, app) = (Editor([7; 32]), target("team/app"));
    let shown = editor.select(&db, &app).unwrap();
    assert_eq!(shown.mode, "MUTABLE");
    let mut save = |revision: &str, mode| editor.update(&mut db, &app, revision, mode);
    assert_eq!(save("", "IMMUTABLE"), Err(Refusal::RevisionRequired));
    assert_eq!(save("ecr-tm-v1.x", "IMMUTABLE"), Err(Refusal::Invalid));
    assert_eq!(save(&shown.revision, "OTHER"), Err(Refusal::Invalid));
    let saved = save(&shown.revision, "IMMUTABLE").unwrap();
    assert_eq!(saved.mode, "IMMUTABLE");
    assert_eq!(save(&shown.revision, "MUTABLE"), Err(Refusal::Stale));
    // A save without a change is a new revision too.
    let same = save(&saved.revision, "IMMUTABLE").unwrap();
    assert_ne!(same.revision, saved.revision);
    assert_eq!(editor.select(&db, &app).as_ref(), Ok(&same));

    let other = Editor([8; 32]).update(&mut db, &app, &same.revision, "MUTABLE");
    assert_eq!(other, Err(Refusal::Stale));
    db.execute("DELETE FROM aws_catalog_resources WHERE id='team/app'", [])
        .unwrap();
    assert_eq!(editor.select(&db, &app), Err(Refusal::Missing));
    create(&mut db, "team/app", "IMMUTABLE");
    let late = editor.update(&mut db, &app, &same.revision, "MUTABLE");
    assert_eq!(late, Err(Refusal::Stale));

    let filtered = editor.select(&db, &target("filtered"));
    assert_eq!(filtered, Err(Refusal::ReadOnly));
    for wrong in [
        Target {
            registry: "111122223333".into(),
            ..target("team/app")
        },
        Target {
            region: "us-west-2".into(),
            ..target("team/app")
        },
        Target {
            arn: target("filtered").arn,
            ..target("team/app")
        },
        target("Team"),
    ] {
        assert_eq!(editor.select(&db, &wrong), Err(Refusal::Invalid));
    }
}
