//! Local B2BI profile requests are history only. A pending request never
//! changes the enforced profile capacity.
use super::{QUOTA, arn, available, page, requested_arn};
use crate::{
    dispatch::Fields,
    generate::Generator,
    lookup::Lookup,
    mutation,
    raw::{Fault, Raw},
    references::Result,
    store,
    value::{Canonical, Failure},
};
use rusqlite::{Connection, OptionalExtension, params};

const CAPACITY: i64 = 1000;
const WINDOW_MS: i64 = 90 * 24 * 60 * 60 * 1000;
const SELECT: &str =
    "SELECT seq,id,requester,status,desired,created_ms FROM aws_b2bi_profile_quota_requests";

#[derive(Debug, PartialEq)]
struct Record {
    seq: i64,
    id: String,
    requester: String,
    status: String,
    desired: f64,
    created_ms: i64,
}

impl Record {
    fn scan(row: &rusqlite::Row<'_>) -> rusqlite::Result<Self> {
        Ok(Self {
            seq: row.get(0)?,
            id: row.get(1)?,
            requester: row.get(2)?,
            status: row.get(3)?,
            desired: row.get(4)?,
            created_ms: row.get(5)?,
        })
    }

    fn read(db: &Connection, region: &str, id: &str) -> store::Result<Option<Self>> {
        Ok(db
            .query_row(
                &format!("{SELECT} WHERE region=? AND id=?"),
                [region, id],
                Self::scan,
            )
            .optional()?)
    }

    fn output(self, quota_arn: String) -> Result<Raw> {
        let when = Canonical::Float(self.created_ms as f64 / 1000.0)
            .stored()
            .map_err(Failure::from)?;
        Ok(Raw::Object(Fields::from([
            ("Id".into(), Raw::String(self.id)),
            ("Requester".into(), Raw::String(self.requester)),
            ("ServiceCode".into(), Raw::String("b2bi".into())),
            ("QuotaCode".into(), Raw::String(QUOTA.into())),
            ("QuotaName".into(), Raw::String("Profiles".into())),
            ("QuotaArn".into(), Raw::String(quota_arn)),
            ("GlobalQuota".into(), Raw::Bool(false)),
            (
                "DesiredValue".into(),
                Canonical::Float(self.desired)
                    .stored()
                    .map_err(Failure::from)?,
            ),
            ("Created".into(), when.clone()),
            ("LastUpdated".into(), when),
            ("Status".into(), Raw::String(self.status)),
            (
                "QuotaRequestedAtLevel".into(),
                Raw::String("ACCOUNT".into()),
            ),
        ])))
    }
}

fn failure(kind: &str, code: Option<&str>, message: &str) -> Failure {
    Failure {
        fault: Fault {
            kind: kind.into(),
            message: message.into(),
        },
        code: code.map(str::to_owned),
        fields: Fields::new(),
    }
}

fn now(q: &Lookup<'_, '_, '_, '_>) -> store::Result<i64> {
    i64::try_from(q.env.now.unix_timestamp_nanos().div_euclid(1_000_000))
        .map_err(|_| store::Error::Invalid("quota timestamp out of range"))
}

fn text<'a>(input: &'a Fields, key: &str) -> &'a str {
    match input.get(key) {
        Some(Raw::String(s)) => s,
        _ => "",
    }
}

pub(super) fn run(q: &mut Lookup<'_, '_, '_, '_>, limit: i64, key: &[u8; 32]) -> Result<Fields> {
    let scoped = match q.call.name {
        "RequestServiceQuotaIncrease" | "ListRequestedServiceQuotaChangeHistoryByQuota" => true,
        "ListRequestedServiceQuotaChangeHistory" | "GetRequestedServiceQuotaChange" => false,
        _ => return Err(store::Error::Invalid("unsupported quota request operation").into()),
    };
    if scoped {
        let resource = requested_arn(q);
        q.auth.authorize(&resource)?;
        if !available(q, limit) {
            return Err(failure(
                "notfound",
                None,
                "The requested quota is unavailable in this Region.",
            )
            .into());
        }
    } else {
        q.auth.authorize("*")?;
    }
    let record = match q.call.name {
        "RequestServiceQuotaIncrease" => request(q, limit)?,
        "GetRequestedServiceQuotaChange" => {
            Record::read(q.db, &q.call.region, text(q.input, "RequestId"))?.ok_or_else(|| {
                failure(
                    "notfound",
                    None,
                    "The quota increase request does not exist.",
                )
            })?
        }
        _ => return history(q, key, scoped),
    };
    Ok(Fields::from([(
        "RequestedQuota".into(),
        record.output(arn(q))?,
    )]))
}

fn request(q: &mut Lookup<'_, '_, '_, '_>, limit: i64) -> Result<Record> {
    if q.input.contains_key("ContextId") {
        return Err(Failure::from(Fault::invalid(
            "This quota accepts account-level requests only.",
        ))
        .into());
    }
    let desired = match q.input.get("DesiredValue") {
        Some(Raw::Number(s)) => s.parse::<f64>().ok(),
        _ => None,
    }
    .ok_or(store::Error::Invalid("expected modeled quota value"))?;
    if desired <= limit as f64 {
        return Err(Failure::from(Fault::invalid(
            "DesiredValue must exceed the currently applied quota.",
        ))
        .into());
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    let (count, pending): (i64, bool) = tx
        .query_row(
            "SELECT count(*),coalesce(max(region=? AND status='PENDING'),0)
         FROM aws_b2bi_profile_quota_requests",
            [&q.call.region],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .map_err(store::Error::from)?;
    if pending {
        return Err(failure(
            "conflict",
            Some("ResourceAlreadyExistsException"),
            "This quota already has a pending increase request.",
        )
        .into());
    }
    if count >= CAPACITY {
        return Err(failure(
            "limit",
            Some("QuotaExceededException"),
            "The local quota request history is full.",
        )
        .into());
    }
    let id = Generator::parse("uuid")
        .and_then(|g| g.issue("", q.env.entropy))
        .map_err(|_| store::Error::Invalid("quota request ID generation failed"))?;
    let status = if matches!(q.input.get("SupportCaseAllowed"), Some(Raw::Bool(false))) {
        "NOT_APPROVED"
    } else {
        "PENDING"
    };
    let created_ms = now(q)?;
    tx.execute(
        "INSERT INTO aws_b2bi_profile_quota_requests
                (id,region,requester,desired,status,created_ms) VALUES(?,?,?,?,?,?)",
        params![
            id,
            q.call.region,
            q.call.principal,
            desired,
            status,
            created_ms
        ],
    )
    .map_err(store::Error::from)?;
    let record = Record {
        seq: tx.last_insert_rowid(),
        id,
        requester: q.call.principal.into(),
        status: status.into(),
        desired,
        created_ms,
    };
    if Record::read(&tx, &q.call.region, &record.id)?.as_ref() != Some(&record) {
        return Err(store::Error::Invalid(
            "saved quota increase does not match acknowledged request",
        )
        .into());
    }
    mutation::commit(q.call.request, tx)?;
    Ok(record)
}

fn history(q: &Lookup<'_, '_, '_, '_>, key: &[u8; 32], by_quota: bool) -> Result<Fields> {
    let before = page::boundary(q, key)?;
    let limit = match q.input.get("MaxResults") {
        Some(Raw::Number(n)) => n
            .parse::<i64>()
            .map_err(|_| store::Error::Invalid("expected modeled history limit"))?,
        _ => 100,
    };
    let mut out = Fields::new();
    let mut items = Vec::new();
    if text(q.input, "QuotaRequestedAtLevel") == "RESOURCE"
        || matches!(q.input.get("ServiceCode"), Some(Raw::String(s)) if s != "b2bi")
    {
        out.insert("RequestedQuotas".into(), Raw::Array(items));
        return Ok(out);
    }
    let (first, end) = if by_quota {
        (i64::MIN, i64::MAX)
    } else {
        let end = now(q)?;
        (end - WINDOW_MS, end)
    };
    let status = text(q.input, "Status");
    let sql = format!(
        "{SELECT} WHERE region=? AND seq<? AND created_ms BETWEEN ? AND ?
            AND (?='' OR status=?) ORDER BY seq DESC LIMIT ?"
    );
    let mut stmt = q.db.prepare(&sql).map_err(store::Error::from)?;
    let rows = stmt
        .query_map(
            params![q.call.region, before, first, end, status, status, limit + 1],
            Record::scan,
        )
        .map_err(store::Error::from)?;
    let mut last = 0;
    for row in rows {
        let record = row.map_err(store::Error::from)?;
        if items.len() as i64 == limit {
            out.insert("NextToken".into(), Raw::String(page::token(q, key, last)));
            break;
        }
        last = record.seq;
        items.push(record.output(arn(q))?);
    }
    out.insert("RequestedQuotas".into(), Raw::Array(items));
    Ok(out)
}

#[cfg(all(
    test,
    any(feature = "all-services", feature = "service-service-quotas")
))]
mod tests {
    use super::*;
    use crate::{
        authorize::{Checks, Policy},
        dispatch::Context,
        generate::{Entropy, Environment},
        references::Error,
    };
    const REQUEST: &str = "RequestServiceQuotaIncrease";
    const HISTORY: &str = "ListRequestedServiceQuotaChangeHistory";
    const BY_QUOTA: &str = "ListRequestedServiceQuotaChangeHistoryByQuota";
    const GET: &str = "GetRequestedServiceQuotaChange";
    const REGION: &str = "us-east-1";

    struct Fixed;
    impl Entropy for Fixed {
        fn fill(&mut self, bytes: &mut [u8]) -> anyhow::Result<()> {
            bytes.fill(7);
            Ok(())
        }
    }
    impl Policy for Fixed {
        fn decide(&mut self, _: &str, _: &str, _: &str) -> std::result::Result<String, Failure> {
            Ok("allowed".into())
        }
    }

    fn call(db: &Connection, name: &str, input: &Fields) -> Result<Fields> {
        let service = crate::load("service-quotas").unwrap();
        let crate::Route::Declared { spec, .. } = service.route(name) else {
            panic!("missing quota operation")
        };
        let call = Context {
            service: &service,
            name,
            spec,
            request: &http::Request::new(vec![]),
            principal: "caller",
            endpoint: REGION,
            region: REGION.into(),
            caller_region: REGION.into(),
            request_id: "rid",
        };
        let mut policy = Fixed;
        let mut auth = Checks::new(&call, input, "account", &mut policy);
        let mut env = Environment {
            region: REGION,
            account: "account",
            principal: "caller",
            now: time::OffsetDateTime::UNIX_EPOCH,
            entropy: &mut Fixed,
        };
        run(
            &mut Lookup {
                rds: Default::default(),
                db,
                call: &call,
                input,
                env: &mut env,
                auth: &mut auth,
                owner: None,
                ancestor: None,
            },
            5,
            &[4; 32],
        )
    }
    fn profile() -> Fields {
        Fields::from([
            ("ServiceCode".into(), Raw::String("b2bi".into())),
            ("QuotaCode".into(), Raw::String(QUOTA.into())),
        ])
    }
    fn increase() -> Fields {
        let mut input = profile();
        input.insert("DesiredValue".into(), Raw::Number("8.5".into()));
        input
    }

    #[test]
    fn pending_conflicts_even_with_declined_support_and_full_history() {
        let db = store::testing::db();
        let mut input = increase();
        let created = call(&db, REQUEST, &input).unwrap();
        let Raw::Object(row) = &created["RequestedQuota"] else {
            panic!()
        };
        assert_eq!(text(row, "Status"), "PENDING");
        assert_eq!(text(row, "Requester"), "caller");
        assert_eq!(row["DesiredValue"], Raw::Number("8.5".into()));
        let get = Fields::from([("RequestId".into(), row["Id"].clone())]);
        assert_eq!(created, call(&db, GET, &get).unwrap());
        db.execute(
            "WITH RECURSIVE ids(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM ids WHERE n<999)
        INSERT INTO aws_b2bi_profile_quota_requests(id,region,requester,desired,status,created_ms)
        SELECT n,'us-west-2','other',8,'NOT_APPROVED',0 FROM ids",
            [],
        )
        .unwrap();
        input.insert("SupportCaseAllowed".into(), Raw::Bool(false));
        let Err(Error::Modeled(e)) = call(&db, REQUEST, &input) else {
            panic!()
        };
        assert_eq!(e.code.as_deref(), Some("ResourceAlreadyExistsException"));
        db.execute(
            "UPDATE aws_b2bi_profile_quota_requests SET status='NOT_APPROVED'",
            [],
        )
        .unwrap();
        let Err(Error::Modeled(e)) = call(&db, REQUEST, &input) else {
            panic!()
        };
        assert_eq!(e.code.as_deref(), Some("QuotaExceededException"));
    }

    #[test]
    fn altered_receipt_rolls_back() {
        let db = store::testing::db();
        db.execute_batch(
            "CREATE TRIGGER alter_record AFTER INSERT ON aws_b2bi_profile_quota_requests
            BEGIN UPDATE aws_b2bi_profile_quota_requests SET desired=7 WHERE seq=new.seq; END;",
        )
        .unwrap();
        let mut input = increase();
        input.insert("SupportCaseAllowed".into(), Raw::Bool(false));
        assert!(matches!(
            call(&db, REQUEST, &input),
            Err(Error::Store(store::Error::Invalid(_)))
        ));
        db.execute_batch("DROP TRIGGER alter_record").unwrap();
        let created = call(&db, REQUEST, &input).unwrap();
        let Raw::Object(row) = &created["RequestedQuota"] else {
            panic!()
        };
        assert_eq!(text(row, "Status"), "NOT_APPROVED");
    }

    fn ids(page: &Fields) -> Vec<&str> {
        let Raw::Array(items) = &page["RequestedQuotas"] else {
            panic!()
        };
        items
            .iter()
            .map(|item| match item {
                Raw::Object(r) => text(r, "Id"),
                _ => panic!(),
            })
            .collect()
    }

    #[test]
    fn history_is_region_scoped_and_stable_across_insertions() {
        let db = store::testing::db();
        let insert = |id: &str, region: &str, ms: i64| {
            db.execute("INSERT INTO aws_b2bi_profile_quota_requests(id,region,requester,desired,status,created_ms)
                VALUES(?,?,'other',8,'NOT_APPROVED',?)",params![id,region,ms]).unwrap();
        };
        insert("old", REGION, -WINDOW_MS - 1);
        insert("lower", REGION, -WINDOW_MS);
        insert("upper", REGION, 0);
        insert("future", REGION, 1);
        insert("elsewhere", "us-west-2", 0);
        let mut input = Fields::from([("MaxResults".into(), Raw::Number("1".into()))]);
        let first = call(&db, HISTORY, &input).unwrap();
        assert_eq!(ids(&first), ["upper"]);
        insert("later", REGION, 0);
        input.insert("NextToken".into(), first["NextToken"].clone());
        let next = call(&db, HISTORY, &input).unwrap();
        assert_eq!(ids(&next), ["lower"]);
        assert!(!next.contains_key("NextToken"));
        let all = call(&db, BY_QUOTA, &profile()).unwrap();
        assert_eq!(ids(&all), ["later", "future", "upper", "lower", "old"]);
    }
}
