use super::*;

const NOW: &str = "2026-01-01T00:00:00.000Z";
fn setup() -> Connection {
    let mut db = Connection::open_in_memory().unwrap();
    db.execute_batch(include_str!(
        "../../../../generated/schema/vmware-cloud.sql"
    ))
    .unwrap();
    let tx = db.transaction().unwrap();
    assert_eq!(initialize(&tx, "org", "account", NOW).unwrap(), "org");
    assert_eq!(initialize(&tx, "next", "other", "later").unwrap(), "org");
    tx.commit().unwrap();
    db
}

fn request<'a>(method: &'a str, path: &'a str) -> Request<'a> {
    Request {
        owner: "owner",
        subject: "owner",
        method,
        path,
        query: &[],
        body: b"",
        now: NOW,
        task_id: "done",
    }
}

#[test]
fn organization_and_account_inventory() {
    let mut db = setup();
    let list = || request("GET", "/vmc/api/orgs");
    let get = || request("GET", "/vmc/api/orgs/org");
    assert_eq!(
        handle(
            &mut db,
            Request {
                subject: "guest",
                ..list()
            }
        ),
        (200, json!([]))
    );
    assert_eq!(
        handle(
            &mut db,
            Request {
                subject: "guest",
                ..get()
            }
        )
        .0,
        403
    );
    assert_eq!(
        handle(
            &mut db,
            Request {
                subject: "",
                ..get()
            }
        )
        .0,
        401
    );
    assert_eq!(
        handle(&mut db, request("GET", "/vmc/api/orgs/other")).0,
        404
    );
    let org = handle(&mut db, get()).1;
    assert_eq!(org["project_state"], "CREATED");
    assert_eq!(handle(&mut db, list()).1, json!([org]));
    let accounts = || request("GET", "/vmc/api/orgs/org/account-link/connected-accounts");
    let account = handle(&mut db, accounts()).1;
    assert_eq!(account[0]["id"], "account");
    assert_eq!(account[0]["account_number"], "000000000000");
    assert_eq!(
        handle(
            &mut db,
            Request {
                query: &[("provider", "ZeroCloud")],
                ..accounts()
            }
        )
        .1,
        json!([])
    );
}

#[test]
fn saved_configuration_and_tasks() {
    let mut db = setup();
    let original = json!({"sddc":{"id":"lab","org_id":"org","version":1,"name":"original","sddc_state":"FAILED",
        "resource_config":{"clusters":[{"cluster_id":"primary"}]}},"clusters":1,"connections":[]});
    db.execute(
        "INSERT INTO vmware_cloud_sddcs(id,document) VALUES('lab',?)",
        [original.to_string()],
    )
    .unwrap();
    db.execute(
        "INSERT INTO vmware_cloud_tasks(id,document) VALUES('first',?)",
        [json!({"id":"first","status":"FAILED"}).to_string()],
    )
    .unwrap();
    let item = |method| request(method, "/vmc/api/orgs/org/sddcs/lab");
    let list = || request("GET", "/vmc/api/orgs/org/sddcs");
    let primary = || request("GET", "/vmc/api/orgs/org/sddcs/lab/primarycluster");
    assert_eq!(
        handle(&mut db, primary()).1,
        json!({"cluster_id":"primary"})
    );
    assert_eq!(handle(&mut db, list()).1, json!([original["sddc"]]));
    let renamed = handle(
        &mut db,
        Request {
            body: br#"{"name":"renamed"}"#,
            ..item("PATCH")
        },
    )
    .1;
    assert_eq!(renamed["version"], 2);
    assert_eq!(renamed["name"], "renamed");
    assert_eq!(renamed["updated_by_user_id"], "owner");
    assert_eq!(
        handle(
            &mut db,
            Request {
                task_id: "first",
                ..item("DELETE")
            }
        )
        .0,
        500
    );
    assert_eq!(handle(&mut db, item("GET")).1, renamed);
    let done = handle(&mut db, item("DELETE")).1;
    assert_eq!(done["task_type"], "SDDC-DELETE");
    assert_eq!(done["status"], "FINISHED");
    assert_eq!(handle(&mut db, list()).1, json!([]));
    let gone = handle(&mut db, item("GET")).1;
    assert_eq!(gone["sddc_state"], "DELETED");
    assert_eq!(gone["resource_config"]["clusters"], json!([]));
    assert_eq!(
        handle(
            &mut db,
            Request {
                query: &[("includeDeleted", "true")],
                ..list()
            }
        )
        .1,
        json!([gone])
    );
    assert_eq!(handle(&mut db, primary()).0, 400);
    assert_eq!(
        handle(&mut db, request("GET", "/vmc/api/orgs/org/tasks")).1,
        json!([done,{"id":"first","status":"FAILED"}])
    );
    let task = |method| request(method, "/vmc/api/orgs/org/tasks/done");
    assert_eq!(handle(&mut db, task("GET")).1, done);
    assert_eq!(
        handle(
            &mut db,
            Request {
                query: &[("action", "cancel")],
                ..task("POST")
            }
        )
        .0,
        400
    );
}

#[test]
fn deletion_retains_ten_records_and_five_hundred_tasks() {
    let mut db = setup();
    for seq in 1..=500 {
        let id = seq.to_string();
        db.execute(
            "INSERT INTO vmware_cloud_tasks(id,document) VALUES(?,?)",
            params![id, json!({"id":id}).to_string()],
        )
        .unwrap();
    }
    for seq in 1..=11 {
        let id = seq.to_string();
        let record = json!({"sddc":{"id":id,"version":1,"sddc_state":"FAILED","resource_config":{"clusters":[]}}});
        db.execute(
            "INSERT INTO vmware_cloud_sddcs(id,document) VALUES(?,?)",
            params![id, record.to_string()],
        )
        .unwrap();
        let path = format!("/vmc/api/orgs/org/sddcs/{id}");
        assert_eq!(
            handle(
                &mut db,
                Request {
                    task_id: &format!("task-{id}"),
                    ..request("DELETE", &path)
                }
            )
            .0,
            200
        );
    }
    let tasks = handle(&mut db, request("GET", "/vmc/api/orgs/org/tasks")).1;
    assert_eq!(tasks.as_array().unwrap().len(), 500);
    assert_eq!(tasks[499]["id"], "12");
    let records = handle(
        &mut db,
        Request {
            query: &[("includeDeleted", "true")],
            ..request("GET", "/vmc/api/orgs/org/sddcs")
        },
    )
    .1;
    assert_eq!(records.as_array().unwrap().len(), 10);
    assert_eq!(records[0]["id"], "2");
    assert_eq!(records[9]["id"], "11");
}
