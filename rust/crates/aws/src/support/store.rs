//! AWS Support after the shared ingress has authenticated the local author.
//! Supply the same private, per-process and per-team paging key on every call,
//! and generate identifiers with the host's random_text function.
#[path = "files.rs"]
mod files;
#[path = "read.rs"]
mod read;
use super::rules;
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde::Deserialize;
use serde_json::{Value, json};
use time::{Date, Duration, OffsetDateTime, UtcOffset, format_description::well_known::Rfc3339};
#[derive(Debug, PartialEq)]
pub enum Error {
    AccessDeniedException,
    Invalid,
    CaseIdNotFound,
    Internal,
    UnknownOperationException,
    CaseCreationLimitExceeded,
    AttachmentSetIdNotFound,
    AttachmentSetExpired,
    AttachmentSetSizeLimitExceeded,
    AttachmentLimitExceeded,
    AttachmentIdNotFound,
}

impl From<rules::Error> for Error {
    fn from(err: rules::Error) -> Self {
        match err {
            rules::Error::Invalid => Self::Invalid,
            rules::Error::CaseCreationLimitExceeded => Self::CaseCreationLimitExceeded,
            rules::Error::AttachmentSetIdNotFound => Self::AttachmentSetIdNotFound,
            rules::Error::AttachmentSetExpired => Self::AttachmentSetExpired,
            rules::Error::AttachmentSetSizeLimitExceeded => Self::AttachmentSetSizeLimitExceeded,
            rules::Error::AttachmentLimitExceeded => Self::AttachmentLimitExceeded,
        }
    }
}

impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        Self::Internal
    }
}
type Result<T> = std::result::Result<T, Error>;
type Random<'a> = &'a mut dyn FnMut() -> Result<String>;
fn micros(t: OffsetDateTime) -> i64 {
    t.unix_timestamp_nanos().div_euclid(1000) as i64
}
fn timestamp(us: i64) -> Result<String> {
    OffsetDateTime::from_unix_timestamp_nanos(i128::from(us) * 1000)
        .map_err(|_| Error::Internal)?
        .format(&Rfc3339)
        .map_err(|_| Error::Internal)
}
fn oldest(now: OffsetDateTime) -> Result<i64> {
    // Go AddDate normalizes leap day to March 1 in non-leap years.
    let first =
        Date::from_calendar_date(now.year() - 1, now.month(), 1).map_err(|_| Error::Internal)?;
    Ok(micros(now.replace_date(
        first + Duration::days(i64::from(now.day() - 1)),
    )))
}
fn prune(tx: &Transaction<'_>, now: OffsetDateTime) -> Result<()> {
    tx.execute(
        "DELETE FROM aws_support_cases WHERE created_us < ?",
        [oldest(now)?],
    )?;
    tx.execute("DELETE FROM aws_support_staged_files WHERE set_id IN (SELECT set_id FROM aws_support_attachment_sets WHERE expires_us <= ?)",[micros(now)])?;
    tx.execute(
        "DELETE FROM aws_support_attachment_sets WHERE expires_us < ?",
        [micros(now - Duration::days(1))],
    )?;
    Ok(())
}
fn one(tx: &Transaction<'_>, sql: &str, args: impl rusqlite::Params) -> Result<()> {
    let before = tx.total_changes();
    if tx.execute(sql, args)? != 1 || tx.total_changes() - before != 1 {
        return Err(Error::Internal);
    }
    Ok(())
}
fn status(tx: &Transaction<'_>, id: &str, cutoff: i64) -> Result<String> {
    tx.query_row(
        "SELECT status FROM aws_support_cases WHERE case_id=? AND created_us>=?",
        params![id, cutoff],
        |r| r.get(0),
    )
    .optional()?
    .ok_or(Error::CaseIdNotFound)
}

fn resolve(tx: Transaction<'_>, id: &str, now: OffsetDateTime) -> Result<Value> {
    let now = now.to_offset(UtcOffset::UTC);
    prune(&tx, now)?;
    if id.is_empty() {
        return Err(Error::Invalid);
    }
    let initial = status(&tx, id, oldest(now)?)?;
    if initial != "resolved" {
        one(
            &tx,
            "UPDATE aws_support_cases SET status='resolved' WHERE case_id=? AND status=?",
            [id, &initial],
        )?;
        if status(&tx, id, 0)? != "resolved" {
            return Err(Error::Internal);
        }
    }
    tx.commit()?;
    Ok(json!({"initialCaseStatus":initial,"finalCaseStatus":"resolved"}))
}

fn nil_if_empty<T: serde::Serialize, S: serde::Serializer>(
    items: &[T],
    serializer: S,
) -> std::result::Result<S::Ok, S::Error> {
    serde::Serialize::serialize(&(!items.is_empty()).then_some(items), serializer)
}
#[derive(Default, Deserialize, serde::Serialize)]
#[serde(default, deny_unknown_fields, rename_all = "camelCase")]
struct Input {
    subject: String,
    communication_body: String,
    case_id: String,
    #[serde(serialize_with = "nil_if_empty")]
    case_id_list: Vec<String>,
    display_id: String,
    attachment_set_id: String,
    attachment_id: String,
    #[serde(serialize_with = "nil_if_empty")]
    attachments: Vec<files::File>,
    language: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    service_code: String,
    issue_type: String,
    include_resolved_cases: bool,
    include_communications: Option<bool>,
    after_time: String,
    before_time: String,
    max_results: usize,
    next_token: String,
}
fn parse(body: &[u8], fields: &[&str]) -> Result<Input> {
    if body.len() > 288 * 1024 {
        return Err(Error::Invalid);
    }
    let input: Input = serde_json::from_slice(body).map_err(|_| Error::Invalid)?;
    let object: serde_json::Map<String, Value> =
        serde_json::from_slice(body).map_err(|_| Error::Invalid)?;
    for (k, v) in object {
        if !fields.contains(&k.as_str())
            || v.is_null()
            || v == ""
            || (k == "maxResults" && !(10..=100).contains(&input.max_results))
        {
            return Err(Error::Invalid);
        }
    }
    Ok(input)
}

pub struct Store<'a> {
    pub author: &'a str,
    pub now: OffsetDateTime,
    pub paging_key: &'a [u8; 32],
    pub random: Random<'a>,
}
impl Store<'_> {
    pub fn run_checked(
        &mut self,
        db: &mut Connection,
        operation: &str,
        body: &[u8],
        allowed: impl FnOnce(&Connection, &str, &str) -> Result<bool>,
    ) -> Result<Value> {
        if self.author.is_empty() {
            return Err(Error::AccessDeniedException);
        }
        let fields: &[&str] = match operation {
            "CreateCase" => &[
                "subject",
                "communicationBody",
                "serviceCode",
                "language",
                "issueType",
                "attachmentSetId",
            ],
            "AddAttachmentsToSet" => &["attachmentSetId", "attachments"],
            "AddCommunicationToCase" => &["caseId", "communicationBody", "attachmentSetId"],
            "DescribeCases" => &[
                "caseIdList",
                "displayId",
                "includeResolvedCases",
                "includeCommunications",
                "nextToken",
                "maxResults",
            ],
            "DescribeCommunications" => &[
                "caseId",
                "beforeTime",
                "afterTime",
                "nextToken",
                "maxResults",
            ],
            "DescribeAttachment" => &["attachmentId"],
            "ResolveCase" => &["caseId"],
            _ => return Err(Error::UnknownOperationException),
        };
        let tx = db.transaction()?;
        if !allowed(&tx, &format!("support:{operation}"), "*")? {
            return Err(Error::AccessDeniedException);
        }
        let mut input = parse(body, fields)?;
        let now = self.now.to_offset(UtcOffset::UTC);
        if operation == "ResolveCase" {
            return resolve(tx, &input.case_id, now);
        }
        let answer = match operation {
            "DescribeAttachment" => files::describe(&tx, &input.attachment_id, oldest(now)?)?,
            "DescribeCases" | "DescribeCommunications" => {
                read::list(self, &tx, operation, &input, oldest(now)?)?
            }
            _ => {
                prune(&tx, now)?;
                match operation {
                    "AddAttachmentsToSet" => files::stage(&tx, input, now, self.random)?,
                    "CreateCase" => self.create(&tx, &mut input, now)?,
                    "AddCommunicationToCase" => {
                        if input.case_id.is_empty()
                            || status(&tx, &input.case_id, oldest(now)?)? == "resolved"
                        {
                            return Err(Error::Invalid);
                        }
                        self.add(&tx, &input)?;
                        json!({"result":true})
                    }
                    _ => return Err(Error::UnknownOperationException),
                }
            }
        };
        tx.commit()?;
        Ok(answer)
    }
    fn create(
        &mut self,
        tx: &Transaction<'_>,
        input: &mut Input,
        now: OffsetDateTime,
    ) -> Result<Value> {
        let (language, kind) = rules::case_fields(
            &input.subject,
            &input.service_code,
            &input.language,
            &input.issue_type,
        )?;
        let count = tx.query_row("SELECT count(*) FROM aws_support_cases", [], |r| r.get(0))?;
        rules::case_capacity(count)?;
        input.case_id = format!(
            "case-{}-{}-{}",
            now.unix_timestamp(),
            now.year(),
            (self.random)()?
        );
        one(
            tx,
            "INSERT INTO aws_support_cases(case_id,subject,created_us,status,language,issue_type) VALUES(?,?,?,'opened',?,?)",
            params![input.case_id, input.subject, micros(now), language, kind],
        )?;
        self.add(tx, input)?;
        if !input.service_code.is_empty() {
            one(
                tx,
                "INSERT INTO aws_support_case_services(case_id,service_code) VALUES(?,?)",
                [&input.case_id, &input.service_code],
            )?;
        }
        Ok(json!({"caseId":input.case_id}))
    }
    fn add(&mut self, tx: &Transaction<'_>, input: &Input) -> Result<()> {
        let count = tx.query_row("SELECT count(*) FROM aws_support_communications", [], |r| {
            r.get(0)
        })?;
        rules::communication(&input.communication_body, count)?;
        one(
            tx,
            "INSERT INTO aws_support_communications(case_id,created_us,author,body) VALUES(?,?,?,?)",
            params![
                input.case_id,
                micros(self.now),
                self.author,
                input.communication_body
            ],
        )?;
        if !input.attachment_set_id.is_empty() {
            files::submit(
                tx,
                &input.attachment_set_id,
                tx.last_insert_rowid(),
                micros(self.now),
                self.random,
            )?;
        }
        Ok(())
    }
}
