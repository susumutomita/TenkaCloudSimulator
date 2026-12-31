// Registration and model decoding belong to the catalog integration.
#[path = "../../catalog-management/src/service-quotas/mod.rs"]
mod quota;
use quota::{Error, History, Host};
use rusqlite::{Connection, Transaction, params};
use serde_json::{Value, json};
const REQUEST: &str = "RequestServiceQuotaIncrease";
const GET: &str = "GetRequestedServiceQuotaChange";
const HISTORY: &str = "ListRequestedServiceQuotaChangeHistory";
const BY_QUOTA: &str = "ListRequestedServiceQuotaChangeHistoryByQuota";
const REGION: &str = "us-east-1";
const TARGET: &str = "arn:aws:servicequotas:us-east-1:000000000000:b2bi/L-05F6A9EF";
const WINDOW_MS: i64 = 90 * 24 * 60 * 60 * 1000;

struct Local<'a> {
    name: &'a str,
    target: &'a str,
    id: &'a str,
    interrupt: bool,
}
impl Host for Local<'_> {
    fn authorize(&mut self, action: &str, resource: &str) -> Result<(), Error> {
        if action != format!("servicequotas:{}", self.name) || resource != self.target {
            return Err(Error::Denied);
        }
        Ok(())
    }
    fn request_id(&mut self) -> Result<String, Error> {
        Ok(self.id.to_owned())
    }
    fn begin<'a>(&mut self, db: &'a mut Connection) -> Result<Transaction<'a>, Error> {
        Ok(db.transaction()?)
    }
    fn commit(&mut self, tx: Transaction<'_>) -> Result<(), Error> {
        if self.interrupt {
            return Err(Error::Interrupted);
        }
        tx.commit()?;
        Ok(())
    }
}
fn init(db: &Connection) {
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
        .unwrap()
}
fn profile() -> Value {
    json!({"ServiceCode":"b2bi","QuotaCode":"L-05F6A9EF"})
}
fn increase() -> Value {
    json!({"ServiceCode":"b2bi","QuotaCode":"L-05F6A9EF","DesiredValue":8.5})
}
fn context() -> History<'static> {
    History {
        account: "000000000000",
        region: REGION,
        principal: "caller",
        now_ms: 0,
        limit: 5,
        key: &[7; 32],
    }
}
fn local(name: &str) -> Local<'_> {
    Local {
        name,
        target: if matches!(name, REQUEST | BY_QUOTA | "GetServiceQuota") {
            TARGET
        } else {
            "*"
        },
        id: "sample",
        interrupt: false,
    }
}
fn call(db: &mut Connection, name: &str, input: &Value) -> Result<Value, Error> {
    context().serve(db, &mut local(name), name, input)
}

// Use the same synthetic process key, host clock and generated IDs as
// the local Go catalog. Close SQLite between every pair of operations.
#[test]
fn discovery_and_requests_match_go_after_reopen() {
    let file = tempfile::NamedTempFile::new().unwrap();
    init(&Connection::open(file.path()).unwrap());
    let key = std::array::from_fn(|i| i as u8);
    let lines = include_str!("service_quotas.jsonl").lines();
    assert_eq!(lines.clone().count(), 30);
    for line in lines {
        let (limit, now_ms, region, name, input, status, expected): (
            i64,
            i64,
            String,
            String,
            Value,
            u16,
            Value,
        ) = serde_json::from_str(line).unwrap();
        let mut db = Connection::open(file.path()).unwrap();
        let mut host = local(&name);
        host.id = expected["RequestedQuota"]["Id"]
            .as_str()
            .unwrap_or("unused");
        let service = History {
            region: &region,
            now_ms,
            limit,
            key: &key,
            principal: "simulator-admin",
            ..context()
        };
        let got = match service.serve(&mut db, &mut host, &name, &input) {
            Ok(v) => (200, v),
            Err(Error::Modeled(code, message)) => (400, json!({"__type":code,"Message":message})),
            Err(e) => panic!("{name}: {e:?}"),
        };
        assert_eq!(got, (status, expected), "{name}");
    }
}
#[test]
fn pending_conflicts_even_with_declined_support_and_full_history() {
    let mut db = Connection::open_in_memory().unwrap();
    init(&db);
    let mut input = increase();
    let created = call(&mut db, REQUEST, &input).unwrap();
    let row = &created["RequestedQuota"];
    assert_eq!(row["Status"], "PENDING");
    assert_eq!(row["Requester"], "caller");
    assert_eq!(row["DesiredValue"], 8.5);
    assert_eq!(
        created,
        call(&mut db, GET, &json!({"RequestId":row["Id"]})).unwrap()
    );
    db.execute(
        "WITH RECURSIVE ids(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM ids WHERE n<999)
 INSERT INTO aws_b2bi_profile_quota_requests(id,region,requester,desired,status,created_ms)
 SELECT n,'us-west-2','other',8,'NOT_APPROVED',0 FROM ids",
        [],
    )
    .unwrap();
    input["SupportCaseAllowed"] = false.into();
    assert!(matches!(
        call(&mut db, REQUEST, &input),
        Err(Error::Modeled("ResourceAlreadyExistsException", _))
    ));
    db.execute(
        "UPDATE aws_b2bi_profile_quota_requests SET status='NOT_APPROVED'",
        [],
    )
    .unwrap();
    assert!(matches!(
        call(&mut db, REQUEST, &input),
        Err(Error::Modeled("QuotaExceededException", _))
    ));
}
#[test]
fn altered_receipt_or_interruption_rolls_back() {
    let mut db = Connection::open_in_memory().unwrap();
    init(&db);
    let mut input = increase();
    input["SupportCaseAllowed"] = false.into();
    let mut host = Local {
        name: REQUEST,
        target: "*",
        id: "sample",
        interrupt: true,
    };
    assert_eq!(
        context().serve(&mut db, &mut host, REQUEST, &input),
        Err(Error::Denied)
    );
    host.target = TARGET;
    assert_eq!(
        context().serve(&mut db, &mut host, REQUEST, &input),
        Err(Error::Interrupted)
    );
    db.execute_batch(
        "CREATE TRIGGER alter_record AFTER INSERT ON aws_b2bi_profile_quota_requests
 BEGIN UPDATE aws_b2bi_profile_quota_requests SET desired=7 WHERE seq=new.seq; END;",
    )
    .unwrap();
    assert_eq!(call(&mut db, REQUEST, &input), Err(Error::Storage));
    db.execute_batch("DROP TRIGGER alter_record").unwrap();
    assert_eq!(
        call(&mut db, HISTORY, &json!({})).unwrap(),
        json!({"RequestedQuotas":[]})
    );
    assert_eq!(
        call(&mut db, REQUEST, &input).unwrap()["RequestedQuota"]["Status"],
        "NOT_APPROVED"
    );
}
fn ids(page: &Value) -> Vec<&str> {
    page["RequestedQuotas"]
        .as_array()
        .unwrap()
        .iter()
        .map(|r| r["Id"].as_str().unwrap())
        .collect()
}
#[test]
fn history_is_region_scoped_and_stable_across_insertions() {
    let mut db = Connection::open_in_memory().unwrap();
    init(&db);
    let insert = |db: &Connection, id: &str, region: &str, ms: i64| {
        db.execute("INSERT INTO aws_b2bi_profile_quota_requests(id,region,requester,desired,status,created_ms)
                VALUES(?,?,'other',8,'NOT_APPROVED',?)",params![id,region,ms]).unwrap();
    };
    insert(&db, "old", REGION, -WINDOW_MS - 1);
    insert(&db, "lower", REGION, -WINDOW_MS);
    insert(&db, "upper", REGION, 0);
    insert(&db, "future", REGION, 1);
    insert(&db, "elsewhere", "us-west-2", 0);
    let mut input = json!({"MaxResults":1});
    let first = call(&mut db, HISTORY, &input).unwrap();
    assert_eq!(ids(&first), ["upper"]);
    insert(&db, "later", REGION, 0);
    input["NextToken"] = first["NextToken"].clone();
    let next = call(&mut db, HISTORY, &input).unwrap();
    assert_eq!(ids(&next), ["lower"]);
    assert!(next.get("NextToken").is_none());
    let all = call(&mut db, BY_QUOTA, &profile()).unwrap();
    assert_eq!(ids(&all), ["later", "future", "upper", "lower", "old"]);
}

#[test]
fn applied_limit_is_supplied_by_the_binding_and_never_raised_by_a_request() {
    let mut db = Connection::open_in_memory().unwrap();
    init(&db);
    let service = History {
        limit: 2,
        ..context()
    };
    let run = |db: &mut Connection, name: &str, input: &Value| {
        service.serve(db, &mut local(name), name, input)
    };
    let default = run(&mut db, "GetAWSDefaultServiceQuota", &profile()).unwrap();
    assert_eq!(default["Quota"]["Value"], 5);
    assert!(default["Quota"].get("QuotaArn").is_none());
    let mut input = increase();
    input["DesiredValue"] = "3".into();
    assert_eq!(
        run(&mut db, REQUEST, &input),
        Err(Error::Modeled(
            "IllegalArgumentException",
            "DesiredValue must be a JSON number."
        ))
    );
    input["DesiredValue"] = 3.into();
    let rec = run(&mut db, REQUEST, &input).unwrap();
    assert_eq!(rec["RequestedQuota"]["Created"], 0);
    assert_eq!(rec["RequestedQuota"]["Status"], "PENDING");
    let applied = run(&mut db, "GetServiceQuota", &profile()).unwrap();
    assert_eq!(applied["Quota"]["Value"], 2);
    assert_eq!(applied["Quota"]["QuotaArn"], TARGET);
    assert_eq!(run(&mut db, "Unknown", &json!({})), Err(Error::Unsupported));
}
