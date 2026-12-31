#[path = "../src/codecatalyst_projects.rs"]
mod projects;
use projects::{Actor, Error, Operation::*, execute};
use rusqlite::Connection;
use serde_json::json;
#[test]
fn scoped_cursors_and_workflow_cleanup() -> rusqlite::Result<()> {
    let mut db = Connection::open_in_memory()?;
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))?;
    db.execute_batch("INSERT INTO aws_cc_spaces VALUES('one','us-east-1','One','','a'),('two','us-east-1','Two','','b');")?;
    let admin = Actor {
        operator: true,
        authenticated: "simulator-admin",
        selected: "simulator-admin",
        temporary: false,
    };
    let mut headers = http::HeaderMap::new();
    headers.insert("x-simulator-service", "codecatalyst".parse().unwrap());
    let first = || List {
        limit: Some(1),
        token: None,
    };
    assert_eq!(
        execute(
            &mut db,
            &Actor {
                selected: "participant",
                ..admin
            },
            &headers,
            "one",
            first(),
            || panic!()
        ),
        Err(Error::Denied)
    );
    for display in ["a  b", "-demo", "x"] {
        assert_eq!(
            execute(
                &mut db,
                &admin,
                &headers,
                "one",
                Create {
                    display,
                    description: ""
                },
                || panic!()
            ),
            Err(Error::Invalid)
        );
    }
    let mut call = |space, op, cursor: &str| {
        execute(&mut db, &admin, &headers, space, op, || Ok(cursor.into()))
    };
    for (display, cursor) in [("Test Two", "two-id"), ("Test One", "one-id")] {
        call(
            "one",
            Create {
                display,
                description: "",
            },
            cursor,
        )
        .unwrap();
    }
    assert_eq!(
        call(
            "one",
            Create {
                display: "TEST ONE",
                description: ""
            },
            "x"
        ),
        Err(Error::Conflict)
    );
    let page = call("one", first(), "").unwrap();
    assert_eq!(
        page,
        json!({"items":[{"name":"test-one","displayName":"Test One","description":""}],"nextToken":"one-id"})
    );
    let next = || List {
        limit: None,
        token: Some("one-id"),
    };
    assert_eq!(call("two", next(), ""), Err(Error::Invalid));
    assert_eq!(
        call("one", next(), "").unwrap()["items"][0]["name"],
        "test-two"
    );
    let updated = call(
        "one",
        Update {
            project: "test-one",
            description: "Updated",
        },
        "",
    )
    .unwrap();
    assert_eq!(updated["description"], "Updated");
    assert_eq!(call("one", Get("test-one"), "").unwrap(), updated);
    db.execute_batch("INSERT INTO aws_cc_workflows VALUES('one','test-one','id','{}','cursor')")?;
    let deleted = execute(
        &mut db,
        &admin,
        &headers,
        "one",
        Delete("test-one"),
        || panic!(),
    )
    .unwrap();
    assert!(deleted.get("description").is_none());
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_cc_workflows", [], |r| r
            .get::<_, i64>(0))?,
        0
    );
    execute(
        &mut db,
        &admin,
        &headers,
        "one",
        Create {
            display: "Test One",
            description: "",
        },
        || Ok("new-id".into()),
    )
    .unwrap();
    assert_eq!(
        execute(&mut db, &admin, &headers, "one", next(), || panic!()),
        Err(Error::Invalid)
    );
    db.execute_batch("WITH RECURSIVE nums(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM nums WHERE x<98) INSERT INTO aws_cc_projects SELECT 'one','prj'||x,'Prj'||x,'','cursor'||x FROM nums")?;
    assert_eq!(
        execute(
            &mut db,
            &admin,
            &headers,
            "one",
            Create {
                display: "Extra",
                description: ""
            },
            || panic!()
        ),
        Err(Error::Quota)
    );
    Ok(())
}
