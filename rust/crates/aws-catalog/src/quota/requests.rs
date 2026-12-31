//! Local B2BI profile requests are history only. A pending request never
//! changes the enforced profile capacity.
use super::{Error, Fields, History, Host, QUOTA, Result, invalid, missing, page};
use rusqlite::{Connection, OptionalExtension, params};
use serde_json::{Value, json};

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

    fn read(db: &Connection, region: &str, id: &str) -> Result<Option<Self>> {
        Ok(db
            .query_row(
                &format!("{SELECT} WHERE region=? AND id=?"),
                [region, id],
                Self::scan,
            )
            .optional()?)
    }

    fn output(self, quota_arn: String) -> Result<Value> {
        if !self.desired.is_finite() {
            return Err(Error::Storage);
        }
        // Match Go's integral JSON numbers while retaining fractional quota
        // values and millisecond precision.
        let when = if self.created_ms % 1000 == 0 {
            Value::from(self.created_ms / 1000)
        } else {
            Value::from(self.created_ms as f64 / 1000.0)
        };
        let desired = if self.desired.fract() == 0.0 {
            Value::from(self.desired as i64)
        } else {
            Value::from(self.desired)
        };
        Ok(json!({
            "Id": self.id, "Requester": self.requester, "ServiceCode": "b2bi",
            "QuotaCode": QUOTA, "QuotaName": "Profiles", "QuotaArn": quota_arn,
            "GlobalQuota": false, "DesiredValue": desired, "Created": when,
            "LastUpdated": when, "Status": self.status, "QuotaRequestedAtLevel": "ACCOUNT"
        }))
    }
}

impl History<'_> {
    pub(super) fn requests(
        &self,
        db: &mut Connection,
        host: &mut impl Host,
        name: &str,
        input: &Fields,
    ) -> Result<Value> {
        let record = match name {
            "RequestServiceQuotaIncrease" => self.request(db, host, input)?,
            "GetRequestedServiceQuotaChange" => {
                let id = input
                    .get("RequestId")
                    .and_then(Value::as_str)
                    .ok_or(Error::Storage)?;
                Record::read(db, self.region, id)?
                    .ok_or_else(|| missing("The quota increase request does not exist."))?
            }
            "ListRequestedServiceQuotaChangeHistory"
            | "ListRequestedServiceQuotaChangeHistoryByQuota" => {
                return self.history(db, name, input);
            }
            _ => return Err(Error::Unsupported),
        };
        Ok(json!({"RequestedQuota":record.output(self.arn("b2bi",QUOTA))?}))
    }

    fn request(&self, db: &mut Connection, host: &mut impl Host, input: &Fields) -> Result<Record> {
        if input.contains_key("ContextId") {
            return Err(invalid("This quota accepts account-level requests only."));
        }
        let desired = input
            .get("DesiredValue")
            .and_then(Value::as_f64)
            .ok_or(Error::Storage)?;
        if desired <= self.limit as f64 {
            return Err(invalid(
                "DesiredValue must exceed the currently applied quota.",
            ));
        }
        let tx = host.begin(db)?;
        let (count, pending): (i64, bool) = tx.query_row(
            "SELECT count(*),coalesce(max(region=? AND status='PENDING'),0)
             FROM aws_b2bi_profile_quota_requests",
            [self.region],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )?;
        if pending {
            return Err(Error::Modeled(
                "ResourceAlreadyExistsException",
                "This quota already has a pending increase request.",
            ));
        }
        if count >= CAPACITY {
            return Err(Error::Modeled(
                "QuotaExceededException",
                "The local quota request history is full.",
            ));
        }
        let id = host.request_id()?;
        let status = match input.get("SupportCaseAllowed") {
            Some(Value::Bool(false)) => "NOT_APPROVED",
            None | Some(Value::Bool(true)) => "PENDING",
            _ => return Err(Error::Storage),
        };
        let created_ms = self.now_ms;
        if tx.execute(
            "INSERT INTO aws_b2bi_profile_quota_requests
             (id,region,requester,desired,status,created_ms) VALUES(?,?,?,?,?,?)",
            params![id, self.region, self.principal, desired, status, created_ms],
        )? != 1
        {
            return Err(Error::Storage);
        }
        let record = Record {
            seq: tx.last_insert_rowid(),
            id,
            requester: self.principal.into(),
            status: status.into(),
            desired,
            created_ms,
        };
        if Record::read(&tx, self.region, &record.id)?.as_ref() != Some(&record) {
            return Err(Error::Storage);
        }
        host.commit(tx)?;
        Ok(record)
    }

    fn history(&self, db: &Connection, name: &str, input: &Fields) -> Result<Value> {
        let scope = page::Scope {
            operation: name,
            region: self.region,
            principal: self.principal,
            input,
        };
        let before = scope.boundary(self.key)?;
        let limit = match input.get("MaxResults") {
            Some(n) => n
                .as_i64()
                .filter(|n| (1..=100).contains(n))
                .ok_or(Error::Storage)?,
            None => 100,
        };
        let mut items = Vec::new();
        let mut out = json!({"RequestedQuotas":[]});
        if input.get("QuotaRequestedAtLevel").and_then(Value::as_str) == Some("RESOURCE")
            || input.get("ServiceCode").is_some_and(|s| s != "b2bi")
        {
            return Ok(out);
        }
        let (first, end) = if name == "ListRequestedServiceQuotaChangeHistoryByQuota" {
            (i64::MIN, i64::MAX)
        } else {
            (
                self.now_ms.checked_sub(WINDOW_MS).ok_or(Error::Storage)?,
                self.now_ms,
            )
        };
        let status = input
            .get("Status")
            .and_then(Value::as_str)
            .unwrap_or_default();
        let sql = format!(
            "{SELECT} WHERE region=? AND seq<? AND created_ms BETWEEN ? AND ?
             AND (?='' OR status=?) ORDER BY seq DESC LIMIT ?"
        );
        let mut stmt = db.prepare(&sql)?;
        let rows = stmt.query_map(
            params![self.region, before, first, end, status, status, limit + 1],
            Record::scan,
        )?;
        let mut last = 0;
        for row in rows {
            let record = row?;
            if items.len() as i64 == limit {
                out["NextToken"] = scope.token(self.key, last).into();
                break;
            }
            last = record.seq;
            items.push(record.output(self.arn("b2bi", QUOTA))?);
        }
        out["RequestedQuotas"] = items.into();
        Ok(out)
    }
}
