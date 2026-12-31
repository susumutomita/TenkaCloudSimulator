use crate::codecatalyst as projects;
use projects::{Actor, Error, Operation::*, execute};
use rusqlite::Connection;
use serde_json::json;
#[test]
fn scoped_cursors_and_workflow_cleanup() -> rusqlite::Result<()> {
    let mut db = Connection::open_in_memory()?;
    db.execute_batch(include_str!("../../../../generated/schema/default.sql"))?;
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
            || false,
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
                || false,
                &admin,
                &headers,
                "one",
                Create {
                    display,
                    description: ""
                },
                || panic!()
            ),
            Err(Error::Validation(
                "Provide a project displayName of 3 to 63 characters."
            ))
        );
    }
    let mut call = |space, op, cursor: &str| {
        execute(
            &mut db,
            || false,
            &admin,
            &headers,
            space,
            op,
            || Ok(cursor.into()),
        )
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
    assert_eq!(
        call("two", next(), ""),
        Err(Error::Validation("nextToken does not belong to this list."))
    );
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
        || false,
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
        || false,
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
        execute(
            &mut db,
            || false,
            &admin,
            &headers,
            "one",
            next(),
            || panic!()
        ),
        Err(Error::Validation("nextToken does not belong to this list."))
    );
    db.execute_batch("WITH RECURSIVE nums(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM nums WHERE x<98) INSERT INTO aws_cc_projects SELECT 'one','prj'||x,'Prj'||x,'','cursor'||x FROM nums")?;
    assert_eq!(
        execute(
            &mut db,
            || false,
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

use http::Request;
use projects::{fixture::import, http_api::serve};
use serde_json::Value;
const SPACE: &str = "/v1/spaces/demo";
const PROJECTS: &str = "/v1/spaces/demo/projects";
const FLOWS: &str = "/v1/spaces/demo/projects/sample/workflows";
const SEED: &str = r#"{"spaces":[{"name":"demo","regionName":"us-west-2","displayName":"Demo","description":"A & B","projects":[{"displayName":"Sample","workflows":[{"id":"ea19b496-a377-4501-9f34-946fe5eae154","name":"Build","sourceRepositoryName":"repo","sourceBranchName":"main","definition":{"path":".codecatalyst/workflows/build.yaml"},"status":"ACTIVE","runMode":"QUEUED"},{"id":"91112016-c2e9-4156-86ef-de5d9f0874e1","name":"Lint","sourceRepositoryName":"repo","sourceBranchName":"main","definition":{"path":".codecatalyst/workflows/lint.yaml"},"status":"INVALID","runMode":"PARALLEL"}]}]}]}"#;
fn actor() -> Actor<'static> {
    Actor {
        operator: true,
        authenticated: "simulator-admin",
        selected: "simulator-admin",
        temporary: false,
    }
}
fn request(method: &str, path: &str, body: &str) -> Request<Vec<u8>> {
    Request::builder()
        .method(method)
        .uri(path)
        .header("content-type", "application/json")
        .header("x-simulator-service", "codecatalyst")
        .body(body.as_bytes().to_vec())
        .unwrap()
}
fn call(db: &mut Connection, method: &str, path: &str, body: &str, status: u16) -> Value {
    let reply = serve(
        db,
        || false,
        &actor(),
        &request(method, path, body),
        || Ok("new-cursor".into()),
    );
    assert_eq!(
        reply.status(),
        status,
        "{method} {path}: {:?}",
        String::from_utf8_lossy(reply.body())
    );
    assert_eq!(reply.headers()["content-type"], "application/json");
    if status >= 400 {
        assert!(reply.headers().contains_key("x-amzn-errortype"))
    }
    serde_json::from_slice(reply.body()).unwrap()
}
fn seed(db: &mut Connection, data: &str) -> Result<(), Error> {
    let mut n = 0;
    import(db, data.as_bytes(), 1750000000123, || {
        n += 1;
        Ok(format!("cursor-{n}"))
    })
}
#[test]
fn rest_lifecycle_is_atomic_and_deletions_survive_import() -> rusqlite::Result<()> {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path())?;
    let tx = db.transaction()?;
    tx.execute_batch(include_str!("../../../../generated/schema/default.sql"))?;
    tx.commit()?;
    assert_eq!(
        seed(&mut db, &SEED.replace("lint.yaml", "../lint.yaml")),
        Err(Error::Invalid)
    );
    assert_eq!(
        call(&mut db, "POST", "/v1/spaces", "", 200),
        json!({"items":[]})
    );
    seed(&mut db, SEED).unwrap();
    // Go 1.26.3 json.Marshal(codecatalyst.Fixture) + SHA-256. The project
    // description is omitted and the space description contains an ampersand.
    let digest: String = db.query_row("SELECT lower(hex(digest)) FROM aws_cc_import", [], |r| {
        r.get(0)
    })?;
    assert_eq!(
        digest,
        "ed9eca101c9b52dba3dd7f847e5df5339633c4dbcb565c70e680fa4f0047cec6"
    );
    assert_eq!(
        seed(&mut db, &SEED.replace("A & B", "Other")),
        Err(Error::Conflict)
    );
    assert_eq!(
        call(&mut db, "POST", "/v1/spaces", "{}", 200)["items"][0]["name"],
        "demo"
    );
    assert_eq!(call(&mut db, "GET", SPACE, "", 200)["description"], "A & B");
    let changed = call(&mut db, "PATCH", SPACE, r#"{"description":"Changed"}"#, 200);
    assert_eq!(
        changed,
        json!({"name":"demo","description":"Changed","displayName":"Demo"})
    );
    call(&mut db, "DELETE", SPACE, "", 409);
    let created = call(
        &mut db,
        "PUT",
        PROJECTS,
        r#"{"displayName":"Team Site"}"#,
        201,
    );
    assert_eq!(created["name"], "team-site");
    let project = format!("{PROJECTS}/team-site");
    call(
        &mut db,
        "PATCH",
        &project,
        r#"{"description":"Edited"}"#,
        200,
    );
    assert_eq!(
        call(&mut db, "GET", &project, "", 200)["description"],
        "Edited"
    );
    assert_eq!(
        call(&mut db, "POST", PROJECTS, "{}", 200)["items"]
            .as_array()
            .unwrap()
            .len(),
        2
    );
    let page = call(&mut db, "POST", &format!("{FLOWS}?maxResults=1"), "{}", 200);
    assert_eq!(page["items"][0]["name"], "Lint");
    let next = format!(
        "{FLOWS}?maxResults=1&nextToken={}",
        page["nextToken"].as_str().unwrap()
    );
    let page = call(&mut db, "POST", &next, "", 200);
    assert_eq!(page["items"][0]["name"], "Build");
    assert!(page.get("nextToken").is_none());
    let flow = format!("{FLOWS}/EA19B496-A377-4501-9F34-946FE5EAE154");
    let w = call(&mut db, "GET", &flow, "", 200);
    assert_eq!(w["createdTime"], "2025-06-15T15:06:40.123Z");
    assert_eq!(w["spaceName"], "demo");
    assert_eq!(w["projectName"], "sample");
    let sample = format!("{PROJECTS}/sample");
    db.execute_batch("CREATE TRIGGER stop_delete AFTER DELETE ON aws_cc_projects BEGIN SELECT RAISE(ABORT,'halt'); END")?;
    call(&mut db, "DELETE", &sample, "", 500);
    db.execute_batch("DROP TRIGGER stop_delete")?;
    drop(db);
    let mut db = Connection::open(file.path())?;
    import(&mut db, SEED.as_bytes(), 0, || panic!()).unwrap();
    assert_eq!(call(&mut db, "GET", &flow, "", 200), w);
    assert_eq!(
        call(&mut db, "GET", SPACE, "", 200)["description"],
        "Changed"
    );
    call(&mut db, "DELETE", &sample, "", 200);
    call(&mut db, "GET", &flow, "", 404);
    call(&mut db, "DELETE", &project, "", 200);
    call(&mut db, "DELETE", SPACE, "", 200);
    import(&mut db, SEED.as_bytes(), 0, || panic!()).unwrap();
    assert_eq!(
        call(&mut db, "POST", "/v1/spaces", "{}", 200),
        json!({"items":[]})
    );
    Ok(())
}
#[test]
fn failed_requests_do_not_access_storage() {
    let mut db = Connection::open_in_memory().unwrap();
    for body in [
        r#"{"spaces":[],"spaces":[]}"#,
        r#"{"spaces":null}"#,
        r#"{"spaces":[{"Name":"one"}]}"#,
        r#"{"spaces":[["demo","eu-west-1","Demo","",[]]]}"#,
    ] {
        assert_eq!(seed(&mut db, body), Err(Error::Invalid));
    }
    for body in [
        r#"{"DisplayName":"Demo"}"#,
        r#"{"displayName":"Demo","description":null}"#,
        r#"{"displayName":"a","displayName":"Demo"}"#,
        r#"{"displayName":"Demo","role":"owner"}"#,
        r#"{"displayName":"Demo","description":"\ud800"}"#,
        "{}{}",
        &" ".repeat(16385),
    ] {
        call(&mut db, "PUT", PROJECTS, body, 400);
    }
    for query in [
        "maxResults=-1",
        "maxResults=1&maxResults=3",
        "nextToken=",
        "filters=x",
        "maxResults=01",
        "nextToken=%ZZ",
    ] {
        call(&mut db, "POST", &format!("{FLOWS}?{query}"), "{}", 400);
    }
    call(&mut db, "POST", FLOWS, r#"{"maxResults":1}"#, 400);
    call(&mut db, "DELETE", SPACE, "{}", 400);
    call(&mut db, "POST", "/v1/accessTokens", "{}", 501);
    let mut req = request("POST", "/v1/spaces", "{}");
    for a in [
        Actor {
            temporary: true,
            ..actor()
        },
        Actor {
            selected: "reader",
            ..actor()
        },
        Actor {
            operator: false,
            ..actor()
        },
    ] {
        let reply = serve(&mut db, || false, &a, &req, || panic!());
        assert_eq!(reply.status(), 403);
        assert_eq!(reply.headers()["x-amzn-errortype"], "AccessDeniedException");
    }
    req.headers_mut()
        .insert("authorization", "".parse().unwrap());
    assert_eq!(
        serve(&mut db, || false, &actor(), &req, || panic!()).status(),
        403
    );
}

#[test]
fn cancelled_changes_do_not_replace_project_or_remove_workflows() -> rusqlite::Result<()> {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path())?;
    db.execute_batch("PRAGMA foreign_keys=ON")?;
    let tx = db.transaction()?;
    tx.execute_batch(include_str!("../../../../generated/schema/default.sql"))?;
    tx.commit()?;
    seed(&mut db, SEED).unwrap();
    let project = format!("{PROJECTS}/sample");
    let original = call(&mut db, "GET", &project, "", 200);
    let workflows = call(&mut db, "POST", FLOWS, "{}", 200);
    assert_eq!(workflows["items"].as_array().unwrap().len(), 2);
    for (method, path, body) in [
        ("PATCH", project.as_str(), r#"{"description":"New"}"#),
        ("DELETE", project.as_str(), ""),
        ("PUT", PROJECTS, r#"{"displayName":"Another"}"#),
    ] {
        let response = serve(
            &mut db,
            || true,
            &actor(),
            &request(method, path, body),
            || Ok("discarded".into()),
        );
        assert_eq!(response.status(), 500);
    }
    drop(db);
    let mut db = Connection::open(file.path())?;
    assert_eq!(call(&mut db, "GET", &project, "", 200), original);
    assert_eq!(call(&mut db, "POST", FLOWS, "{}", 200), workflows);
    assert_eq!(
        call(&mut db, "POST", PROJECTS, "{}", 200)["items"]
            .as_array()
            .unwrap()
            .len(),
        1
    );
    Ok(())
}
