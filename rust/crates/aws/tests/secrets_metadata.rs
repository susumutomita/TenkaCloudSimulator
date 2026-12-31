#[path = "../src/secretsmanager/mod.rs"]
mod secrets_manager;
use rusqlite::Connection;
use secrets_manager::{Error, delete_secret, update_description};

const REGION: &str = "us-east-1";
const ARN: &str = "arn:aws:secretsmanager:us-east-1:000000000000:secret:team/a-b-A12bxZ";
const NAME: &str = "team/a-b";

fn allow(action: &str, arn: &str) -> Result<(), Error> {
    assert_eq!((action, arn), ("secretsmanager:UpdateSecret", ARN));
    Ok(())
}

fn seed(conn: &mut Connection) -> rusqlite::Result<()> {
    let db = conn.transaction()?;
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))?;
    db.execute(
        "INSERT INTO aws_secret_arns VALUES(?,?,?,10)",
        [ARN, REGION, NAME],
    )?;
    db.execute(
        "INSERT INTO aws_secrets VALUES(?,?,?,'old',10,10)",
        [REGION, ARN, NAME],
    )?;
    db.execute(
        "INSERT INTO aws_secret_versions VALUES(?,?,'v1',X'01',10)",
        [REGION, ARN],
    )?;
    db.execute(
        "INSERT INTO aws_secret_stages VALUES(?,?,'AWSCURRENT','v1')",
        [REGION, ARN],
    )?;
    db.commit()
}

#[test]
fn description_is_atomic_and_leaves_versions_untouched() -> rusqlite::Result<()> {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path())?;
    seed(&mut db)?;
    let token = "文".repeat(32);
    let description = "界".repeat(2048);
    let identity = update_description(
        &mut db,
        REGION,
        NAME,
        &description,
        Some(&token),
        allow,
        || 20,
    )
    .unwrap();
    assert_eq!(
        serde_json::to_value(identity).unwrap(),
        serde_json::json!({"ARN":ARN,"Name":NAME})
    );
    drop(db);
    let mut db = Connection::open(file.path())?;
    assert_eq!(
        db.query_row("SELECT description FROM aws_secrets", [], |r| r
            .get::<_, String>(0))?,
        description
    );
    for (id, desc, t, err) in [
        ("other", "", None, Error::ResourceNotFound),
        (
            "arn:aws:secretsmanager:us-west-2:000000000000:secret:team/a-b-A12bxZ",
            "",
            None,
            Error::InvalidParameter,
        ),
        (NAME, "", Some("short"), Error::InvalidParameter),
        (
            NAME,
            &format!("{description}x"),
            None,
            Error::InvalidParameter,
        ),
    ] {
        assert_eq!(
            update_description(&mut db, REGION, id, desc, t, |_, _| panic!(), || panic!()),
            Err(err)
        );
    }
    assert_eq!(
        update_description(
            &mut db,
            REGION,
            ARN,
            "",
            None,
            |_, _| Err(Error::AccessDenied),
            || panic!()
        ),
        Err(Error::AccessDenied)
    );
    for trigger in [
        "BEFORE UPDATE ON aws_secrets BEGIN SELECT RAISE(IGNORE); END",
        "AFTER UPDATE ON aws_secrets BEGIN UPDATE aws_secrets SET created=11; END",
    ] {
        db.execute_batch(&format!("CREATE TRIGGER fault {trigger};"))?;
        assert_eq!(
            update_description(&mut db, REGION, ARN, "", None, allow, || 30),
            Err(Error::Internal)
        );
        db.execute_batch("DROP TRIGGER fault;")?;
        assert!(db.query_row(
            "SELECT description=? AND created=10 AND changed=20 FROM aws_secrets",
            [&description],
            |r| r.get::<_, bool>(0)
        )?);
    }
    update_description(&mut db, REGION, ARN, "", Some(&token), allow, || 20).unwrap();
    assert!(db.query_row(
        "SELECT description='' AND aws_secrets.created=10 AND changed=20
        AND stage='AWSCURRENT' AND version_id='v1' AND value=X'01'
        FROM aws_secrets JOIN aws_secret_stages USING(region,arn)
        JOIN aws_secret_versions USING(region,arn,version_id)",
        [],
        |r| r.get::<_, bool>(0)
    )?);
    Ok(())
}

#[test]
fn deletion_never_adopts_a_recreated_name() -> rusqlite::Result<()> {
    let mut db = Connection::open_in_memory()?;
    seed(&mut db)?;
    let permit = |action: &str, arn: &str| {
        assert_eq!((action, arn), ("secretsmanager:DeleteSecret", ARN));
        Ok(())
    };
    for (id, force) in [(NAME, true), (ARN, false)] {
        assert_eq!(
            delete_secret(&mut db, REGION, id, force, |_, _| panic!(), || panic!()).unwrap_err(),
            Error::InvalidParameter
        );
    }
    assert_eq!(
        delete_secret(
            &mut db,
            REGION,
            ARN,
            true,
            |_, _| Err(Error::AccessDenied),
            || panic!()
        )
        .unwrap_err(),
        Error::AccessDenied
    );
    db.execute_batch(
        "CREATE TRIGGER block BEFORE DELETE ON aws_secrets BEGIN SELECT RAISE(IGNORE); END;",
    )?;
    assert_eq!(
        delete_secret(&mut db, REGION, ARN, true, permit, || panic!()).unwrap_err(),
        Error::Internal
    );
    db.execute_batch("DROP TRIGGER block;")?;
    let result = delete_secret(&mut db, REGION, ARN, true, permit, || 1250).unwrap();
    assert_eq!(
        serde_json::to_value(result).unwrap(),
        serde_json::json!({"ARN":ARN,"Name":NAME,"DeletionDate":1.25})
    );
    for table in ["aws_secrets", "aws_secret_versions", "aws_secret_stages"] {
        assert_eq!(
            db.query_row(&format!("SELECT COUNT(*) FROM {table}"), [], |r| r
                .get::<_, i64>(0))?,
            0
        );
    }
    let new_arn = "arn:aws:secretsmanager:us-east-1:000000000000:secret:team/a-b-Q22bxA";
    db.execute(
        "INSERT INTO aws_secret_arns VALUES(?,?,?,20)",
        [new_arn, REGION, NAME],
    )?;
    db.execute(
        "INSERT INTO aws_secrets VALUES(?,?,?,'new',20,20)",
        [REGION, new_arn, NAME],
    )?;
    assert_eq!(
        delete_secret(&mut db, REGION, ARN, true, permit, || 2000)
            .unwrap()
            .identity
            .name,
        NAME
    );
    assert!(db.query_row(
        "SELECT arn=? AND (SELECT count(*) FROM aws_secret_arns)=2 FROM aws_secrets",
        [new_arn],
        |r| r.get::<_, bool>(0)
    )?);
    Ok(())
}

#[test]
fn wire_fields_are_operation_specific_and_checked_before_storage() -> rusqlite::Result<()> {
    use secrets_manager::metadata_request;
    let mut db = Connection::open_in_memory()?;
    let target = "secretsmanager.UpdateSecret";
    let oversized = format!("{{}}{}", " ".repeat(512 << 10));
    for body in [
        r#"{"SecretId":"a"}"#,
        r#"{"SecretId":"a","Description":null}"#,
        r#"{"SecretId":"a","Description":"","ClientRequestToken":null}"#,
        r#"{"SecretId":"a","Description":"","Description":"b"}"#,
        r#"{"SecretId":"a","Description":"","SecretString":"x"}"#,
        r#"{"SecretId":"a","Description":"\ud800"}"#,
        r#"{"SecretId":"a","Description":""} {}"#,
        r#"["a",""]"#,
        &oversized,
    ] {
        assert!(matches!(
            metadata_request(
                &mut db,
                REGION,
                target,
                body.as_bytes(),
                |_, _| panic!(),
                || panic!()
            ),
            Err(Error::InvalidParameter)
        ));
    }
    assert!(matches!(
        metadata_request(
            &mut db,
            REGION,
            "secretsmanager.Other",
            b"{}",
            |_, _| panic!(),
            || panic!()
        ),
        Err(Error::UnknownOperation)
    ));
    seed(&mut db)?;
    let body = serde_json::to_vec(
        &serde_json::json!({"SecretId":NAME,"Description":"","ClientRequestToken":"a".repeat(64)}),
    )
    .unwrap();
    let result = metadata_request(&mut db, REGION, target, &body, allow, || 42).unwrap();
    assert_eq!(
        serde_json::to_value(result).unwrap(),
        serde_json::json!({"ARN":ARN,"Name":NAME})
    );
    let body =
        serde_json::to_vec(&serde_json::json!({"SecretId":ARN,"ForceDeleteWithoutRecovery":true}))
            .unwrap();
    let result = metadata_request(
        &mut db,
        REGION,
        "secretsmanager.DeleteSecret",
        &body,
        |action, arn| {
            assert_eq!((action, arn), ("secretsmanager:DeleteSecret", ARN));
            Ok(())
        },
        || 2250,
    )
    .unwrap();
    assert_eq!(
        serde_json::to_value(result).unwrap(),
        serde_json::json!({"ARN":ARN,"Name":NAME,"DeletionDate":2.25})
    );
    Ok(())
}

#[path = "secrets_metadata/service.rs"]
mod service;
