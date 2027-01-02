//! Actual service sources pending shared catalog registration.
use budgets::{Context, Fault, execute};
use rusqlite::Connection;
use serde_json::{Value, json};
use tenka_sim_catalog_management::budgets;
const ACCOUNT: &str = "000000000000";
const CTX: Context = Context {
    account: ACCOUNT,
    now: "2026-01-01T00:00:00Z",
    selected: Some(1),
};
fn setup(db: &Connection) {
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
        .unwrap();
    db.execute_batch(
        "PRAGMA foreign_keys=ON; INSERT INTO aws_catalog_sequence VALUES(1,1);
 INSERT INTO buckets VALUES('sample','us-east-1','today');
 INSERT INTO objects VALUES('sample','a','','','',X'010203');",
    )
    .unwrap();
}
fn grant(_: &str, _: &str) -> bool {
    true
}
fn create() -> Value {
    json!({"AccountId":ACCOUNT,"Budget":{"BudgetName":"native","TimeUnit":"MONTHLY","BudgetType":"USAGE","BudgetLimit":{"Amount":"10","Unit":"Bytes"}},"ResourceTags":[{"Key":"team","Value":"blue"}]})
}
fn runtime(tx: &rusqlite::Transaction<'_>) -> Value {
    let raw: String = tx
        .query_row("SELECT document FROM aws_budget_runtime", [], |r| r.get(0))
        .unwrap();
    serde_json::from_str(&raw).unwrap()
}
fn email(name: &str) -> Value {
    json!({"SubscriptionType":"EMAIL","Address":format!("{name}@example.test")})
}
fn key() -> Value {
    json!({"AccountId":ACCOUNT,"BudgetName":"native"})
}
#[test]
fn scoped_pages_and_tags() {
    let mut db = Connection::open_in_memory().unwrap();
    setup(&db);
    let tx = db.transaction().unwrap();
    let call = |op: &str, v: &Value| execute(&tx, &CTX, op, v, &grant);
    call("CreateBudget", &create()).unwrap();
    let mut other = create();
    other["Budget"]["BudgetName"] = json!("two");
    call("CreateBudget", &other).unwrap();
    let mut page = json!({"AccountId":ACCOUNT,"MaxResults":1});
    let first = call("DescribeBudgets", &page).unwrap();
    assert_eq!(first["Budgets"][0]["BudgetName"], "native");
    page["NextToken"] = first["NextToken"].clone();
    assert_eq!(
        call("DescribeBudgets", &page).unwrap()["Budgets"][0]["BudgetName"],
        "two"
    );
    page["ShowFilterExpression"] = json!(true);
    assert_eq!(call("DescribeBudgets", &page), Err(Fault::InvalidToken));
    let mut tag = json!({"ResourceARN":"arn:aws:budgets::000000000000:budget/native"});
    let mut edit = tag.clone();
    edit["ResourceTags"] = json!([{"Key":"a","Value":"b"}]);
    assert_eq!(
        execute(&tx, &CTX, "TagResource", &edit, &|_, _| false),
        Err(Fault::Denied)
    );
    assert_eq!(
        call("ListTagsForResource", &tag).unwrap()["ResourceTags"],
        create()["ResourceTags"]
    );
    call("TagResource", &edit).unwrap();
    assert_eq!(
        call("ListTagsForResource", &tag).unwrap()["ResourceTags"][0]["Key"],
        "a"
    );
    tag["ResourceTagKeys"] = json!(["a"]);
    call("UntagResource", &tag).unwrap();
    assert_eq!(
        call("ListTagsForResource", &tag).unwrap()["ResourceTags"],
        create()["ResourceTags"]
    );
}
#[test]
fn inline_duplicates_leave_the_budget_name_available() {
    let mut db = Connection::open_in_memory().unwrap();
    setup(&db);
    let tx = db.transaction().unwrap();
    let rule =
        json!({"NotificationType":"ACTUAL","ComparisonOperator":"GREATER_THAN","Threshold":80});
    let notice = |recipients: Value| json!({"Notification":rule,"Subscribers":recipients});
    let first = notice(json!([email("one")]));
    let submit = |notices: Value| {
        let mut request = create();
        request["NotificationsWithSubscribers"] = notices;
        execute(&tx, &CTX, "CreateBudget", &request, &grant)
    };
    assert_eq!(
        submit(json!([first, notice(json!([email("two")]))])),
        Err(Fault::DuplicateThreshold)
    );
    assert_eq!(
        submit(json!([notice(json!([email("one"), email("ONE")]))])),
        Err(Fault::DuplicateSubscriber)
    );
    submit(json!([first])).unwrap();
    assert_eq!(runtime(&tx)["Notifications"].as_array().unwrap().len(), 1);
    assert_eq!(submit(json!([first])), Err(Fault::Duplicate));
}
#[test]
fn monthly_receipts_and_subscriber_ownership() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    setup(&db);
    let tx = db.transaction().unwrap();
    let mut v = create();
    v["Budget"]["BudgetLimit"]["Amount"] = json!("3000");
    let rule = json!({"NotificationType":"ACTUAL","ComparisonOperator":"EQUAL_TO","Threshold":0.1});
    v["NotificationsWithSubscribers"] = json!([{"Notification":rule,"Subscribers":[email("one")]}]);
    execute(&tx, &CTX, "CreateBudget", &v, &grant).unwrap();
    assert_eq!(runtime(&tx)["NextEvent"], 1);
    tx.commit().unwrap();
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    let tx = db.transaction().unwrap();
    let call = |op: &str, v: &Value| execute(&tx, &CTX, op, v, &grant);
    let mut query = key();
    query["Notification"] =
        call("DescribeNotificationsForBudget", &key()).unwrap()["Notifications"][0].clone();
    assert_eq!(query["Notification"]["NotificationState"], "ALARM");
    let mut sub = query.clone();
    sub["Subscriber"] = email("ONE");
    let before = runtime(&tx);
    assert_eq!(call("CreateSubscriber", &sub), Err(Fault::Duplicate));
    assert_eq!(call("DeleteSubscriber", &sub), Err(Fault::Invalid));
    sub["Subscriber"]["Address"] = json!("invalid");
    assert_eq!(call("CreateSubscriber", &sub), Err(Fault::Invalid));
    assert_eq!(runtime(&tx), before);
    sub["Subscriber"] = email("two");
    call("CreateSubscriber", &sub).unwrap();
    query["MaxResults"] = json!(1);
    query["NextToken"] =
        call("DescribeSubscribersForNotification", &query).unwrap()["NextToken"].clone();
    let mut edit = key();
    edit["Notification"] = rule.clone();
    edit["OldSubscriber"] = email("two");
    edit["NewSubscriber"] = email("three");
    call("UpdateSubscriber", &edit).unwrap();
    assert_eq!(
        call("DescribeSubscribersForNotification", &query),
        Err(Fault::InvalidToken)
    );
    call(
        "UpdateBudget",
        &json!({"AccountId":ACCOUNT,"NewBudget":create()["Budget"]}),
    )
    .unwrap();
    let update = json!({"AccountId":ACCOUNT,"NewBudget":v["Budget"]});
    call("UpdateBudget", &update).unwrap();
    let same_month = Context {
        now: "2026-02-01T00:30:00+09:00",
        ..CTX
    };
    execute(&tx, &same_month, "UpdateBudget", &update, &grant).unwrap();
    assert_eq!(runtime(&tx), {
        let mut x = before;
        x["Notifications"][0]["Subscribers"] = json!([email("one"), email("three")]);
        x
    });
    let next = Context {
        now: "2026-02-01T00:00:00Z",
        ..CTX
    };
    execute(&tx, &next, "UpdateBudget", &update, &grant).unwrap();
    assert_eq!(
        runtime(&tx)["Notices"][1]["recipients"],
        json!(["one@example.test", "three@example.test"])
    );
    let mut change = key();
    change["OldNotification"] = rule.clone();
    change["NewNotification"] = rule;
    change["NewNotification"]["Threshold"] = json!(2);
    execute(&tx, &next, "UpdateNotification", &change, &grant).unwrap();
    assert_eq!(
        call("DescribeNotificationsForBudget", &key()).unwrap()["Notifications"][0]["NotificationState"],
        "OK"
    );
    call("DeleteBudget", &key()).unwrap();
    call("CreateBudget", &v).unwrap();
    assert_eq!(
        call("DescribeNotificationsForBudget", &key()),
        Err(Fault::Missing)
    );
}
#[test]
fn manual_proposals_recheck_live_identity_and_keep_history() {
    use budgets::{Identity, execute_with_targets as run};
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    setup(&db);
    let tx = db.transaction().unwrap();
    execute(&tx, &CTX, "CreateBudget", &create(), &grant).unwrap();
    let mut v = json!({"AccountId":ACCOUNT,"BudgetName":"native","NotificationType":"ACTUAL","ActionType":"APPLY_IAM_POLICY","ApprovalModel":"MANUAL","ExecutionRoleArn":"arn:aws:iam::000000000000:role/exec","ActionThreshold":{"ActionThresholdType":"ABSOLUTE_VALUE","ActionThresholdValue":3},"Subscribers":[email("one")],"Definition":{"IamActionDefinition":{"Roles":["review"],"PolicyArn":"arn:aws:iam::000000000000:policy/local"}}});
    let generation = std::cell::Cell::new("v1");
    let targets = |_: &rusqlite::Transaction<'_>, exec: &str, target: &str, policy: &str| {
        assert_eq!(
            (exec, target, policy),
            (
                "arn:aws:iam::000000000000:role/exec",
                "review",
                "arn:aws:iam::000000000000:policy/local"
            )
        );
        Ok(Identity {
            execution: "exec1".into(),
            target: generation.get().into(),
            policy: "local1".into(),
        })
    };
    let op = "CreateBudgetAction";
    assert_eq!(execute(&tx, &CTX, op, &v, &grant), Err(Fault::Unavailable));
    assert_eq!(
        run(&tx, &CTX, op, &v, &|a, _| a != "iam:PassRole", &targets),
        Err(Fault::Denied)
    );
    v["ApprovalModel"] = json!("AUTOMATIC");
    assert_eq!(
        run(&tx, &CTX, op, &v, &grant, &targets),
        Err(Fault::Invalid)
    );
    v["ApprovalModel"] = json!("MANUAL");
    let action = run(&tx, &CTX, op, &v, &grant, &targets).unwrap();
    let arn = format!(
        "arn:aws:budgets::000000000000:budget/native/action/{}",
        action["ActionId"].as_str().unwrap()
    );
    let mut edit = action.clone();
    edit["Subscribers"] = json!([email("two")]);
    let old = runtime(&tx);
    generation.set("v2");
    assert_eq!(
        run(&tx, &CTX, "UpdateBudgetAction", &edit, &grant, &targets),
        Err(Fault::Invalid)
    );
    tx.execute("UPDATE objects SET data=X'01020304'", [])
        .unwrap();
    let update = json!({"AccountId":ACCOUNT,"NewBudget":create()["Budget"]});
    assert_eq!(
        run(&tx, &CTX, "UpdateBudget", &update, &grant, &targets),
        Err(Fault::Invalid)
    );
    assert_eq!(runtime(&tx), old);
    assert_eq!(
        execute(&tx, &CTX, "DescribeBudget", &key(), &grant).unwrap()["Budget"]["CalculatedSpend"]
            ["ActualSpend"]["Amount"],
        "3"
    );
    generation.set("v1");
    run(&tx, &CTX, "UpdateBudgetAction", &edit, &grant, &targets).unwrap();
    run(&tx, &CTX, "UpdateBudget", &update, &grant, &targets).unwrap();
    tx.commit().unwrap();
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    let tx = db.transaction().unwrap();
    assert_eq!(
        execute(&tx, &CTX, "DescribeBudgetAction", &action, &|a, r| a
            == "budgets:DescribeBudgetAction"
            && r == arn)
        .unwrap()["Action"]["Status"],
        "PENDING"
    );
    assert_eq!(runtime(&tx)["Notices"][0]["actionId"], action["ActionId"]);
    let mut page = action.clone();
    page["MaxResults"] = json!(1);
    let first = execute(&tx, &CTX, "DescribeBudgetActionHistories", &page, &grant).unwrap();
    assert_eq!(first["ActionHistories"][0]["EventType"], "SYSTEM");
    page["NextToken"] = first["NextToken"].clone();
    assert_eq!(
        execute(&tx, &CTX, "DescribeBudgetActionHistories", &page, &grant).unwrap()["ActionHistories"]
            [0]["EventType"],
        "UPDATE_ACTION"
    );
    let next = Context {
        now: "2026-02-01T00:00:00Z",
        ..CTX
    };
    run(&tx, &next, "UpdateBudget", &update, &grant, &targets).unwrap();
    assert_eq!(runtime(&tx)["NextEvent"], 2);
    assert_eq!(
        execute(&tx, &next, "DescribeBudgetActionHistories", &page, &grant),
        Err(Fault::InvalidToken)
    );
    execute(&tx, &next, "DeleteBudgetAction", &action, &grant).unwrap();
    assert_eq!(
        execute(&tx, &next, "DescribeBudgetActionsForBudget", &key(), &grant).unwrap()["Actions"],
        json!([])
    );
}

#[test]
fn invalid_owner_limit_blocks_even_absolute_threshold_edits() {
    let mut db = Connection::open_in_memory().unwrap();
    setup(&db);
    let tx = db.transaction().unwrap();
    let call = |op: &str, v: &Value| execute(&tx, &CTX, op, v, &grant);
    let mut v = create();
    let rule = json!({"NotificationType":"ACTUAL","ComparisonOperator":"GREATER_THAN","Threshold":1,"ThresholdType":"ABSOLUTE_VALUE"});
    v["NotificationsWithSubscribers"] = json!([{"Notification":rule,"Subscribers":[email("one")]}]);
    call("CreateBudget", &v).unwrap();
    let before = runtime(&tx);
    tx.execute("UPDATE aws_catalog_resources SET document=json_set(document,'$.BudgetLimit.Amount','unreadable') WHERE kind='budget'",[]).unwrap();
    let mut sub = key();
    sub["Notification"] = rule;
    sub["Subscriber"] = email("two");
    assert_eq!(call("CreateSubscriber", &sub), Err(Fault::Storage));
    assert_eq!(runtime(&tx), before);
    assert_eq!(
        call("DescribeBudget", &key()).unwrap()["Budget"]["BudgetLimit"]["Amount"],
        "unreadable"
    );
    call(
        "UpdateBudget",
        &json!({"AccountId":ACCOUNT,"NewBudget":v["Budget"]}),
    )
    .unwrap();
    call("CreateSubscriber", &sub).unwrap();
    assert_eq!(runtime(&tx)["NextEvent"], 1);
}
