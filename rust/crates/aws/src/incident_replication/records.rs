use super::{Error, INTERNAL, INVALID, Request, Result, encode, one, settings::seconds, timestamp};
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::{Map, Value, json};

type Fields = Map<String, Value>;

struct Record {
    id: String,
    seq: i64,
    generation: i64,
    doc: Fields,
}

impl Record {
    fn load(tx: &Transaction<'_>, arn: &str) -> Result<Option<Self>> {
        let found = tx
            .query_row(
                "SELECT id,seq,generation,document FROM aws_catalog_resources
             WHERE service='ssm-incidents' AND region='aws-global'
             AND kind='incidentRecord' AND parent='' AND arn=?",
                [arn],
                |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get::<_, String>(3)?)),
            )
            .optional()?;
        let Some((id, seq, generation, raw)) = found else {
            return Ok(None);
        };
        let doc: Fields = serde_json::from_str(&raw)?;
        if doc.get("arn").and_then(Value::as_str) != Some(arn) {
            return Err(INTERNAL);
        }
        Ok(Some(Self {
            id,
            seq,
            generation,
            doc,
        }))
    }

    fn view(mut self) -> Result<Value> {
        self.doc.retain(|k, _| {
            matches!(
                k.as_str(),
                "arn"
                    | "automationExecutions"
                    | "chatChannel"
                    | "creationTime"
                    | "dedupeString"
                    | "impact"
                    | "incidentRecordSource"
                    | "lastModifiedBy"
                    | "lastModifiedTime"
                    | "notificationTargets"
                    | "resolvedTime"
                    | "status"
                    | "summary"
                    | "title"
            )
        });
        for key in ["creationTime", "lastModifiedTime", "resolvedTime"] {
            if let Some(value) = self.doc.get_mut(key) {
                *value = seconds(value.as_str().ok_or(INTERNAL)?)?;
            }
        }
        Ok(json!({"incidentRecord":self.doc}))
    }

    fn remove(self, tx: &Transaction<'_>) -> Result<()> {
        tx.execute(
            "DELETE FROM aws_catalog_resources
         WHERE service='ssm-incidents' AND region='aws-global' AND parent=?
         AND kind IN ('timelineEvent','relatedItem','notification')",
            [&self.id],
        )?;
        one(tx.execute(
            "DELETE FROM aws_catalog_resources
         WHERE service='ssm-incidents' AND region='aws-global' AND kind='incidentRecord'
         AND parent='' AND id=? AND seq=? AND generation=?",
            params![self.id, self.seq, self.generation],
        )?)
    }

    fn apply(&mut self, input: &Value, principal: &str, now: &str) -> Result<Fields> {
        let mut changes = Fields::new();
        for key in [
            "title",
            "summary",
            "impact",
            "notificationTargets",
            "status",
            "chatChannel",
        ] {
            let Some(value) = input.get(key) else {
                continue;
            };
            changes.insert(key.into(), value.clone());
            match key {
                "status" if value == self.doc.get(key).ok_or(INTERNAL)? => continue,
                "status" if value == "RESOLVED" => {
                    self.doc.insert("resolvedTime".into(), json!(now));
                }
                "status" => return Err(INVALID),
                "chatChannel" if value.get("empty").is_some() => {
                    self.doc.remove(key);
                    continue;
                }
                _ => (),
            }
            self.doc.insert(key.into(), value.clone());
        }
        // Publishing and delivery receipts belong to the shared SNS integration.
        // Never accept a change that would silently omit either.
        if !changes.is_empty()
            && (self
                .doc
                .get("notificationTargets")
                .is_some_and(|v| v.as_array().is_none_or(|a| !a.is_empty()))
                || self.doc.get("chatChannel").is_some_and(|v| {
                    v.get("chatbotSns")
                        .is_some_and(|t| t.as_array().is_none_or(|a| !a.is_empty()))
                }))
        {
            return Err(Error::UnknownOperationException);
        }
        self.doc.insert("lastModifiedBy".into(), json!(principal));
        self.doc.insert("lastModifiedTime".into(), json!(now));
        Ok(changes)
    }

    fn append_event(
        &self,
        tx: &Transaction<'_>,
        event: &Event<'_>,
        fresh_uuid: impl FnOnce() -> Result<String>,
        request: &Request<'_>,
    ) -> Result<()> {
        let held:i64=tx.query_row("SELECT count(*) FROM aws_catalog_resources
         WHERE service='ssm-incidents' AND region='aws-global' AND kind='timelineEvent' AND parent=?",
         [&self.id],|r|r.get(0))?;
        if held >= 1000 {
            return Ok(());
        }
        let id = fresh_uuid()?;
        let arn = format!("{}/timeline-event/{id}", event.arn);
        let body = json!({"eventId":id,"incidentRecordArn":event.arn,"eventData":encode(event.changes)?,
         "eventType":"SSM Incident Record Update","eventTime":event.now,"eventUpdatedTime":event.now,"eventReferences":[]});
        one(tx.execute(
            "INSERT INTO aws_catalog_resources
         (service,region,kind,parent,id,name,arn,document,tags,seq,generation)
         VALUES('ssm-incidents','aws-global','timelineEvent',?,?,?,?,?,'{}',?,1)",
            params![
                self.id,
                id,
                id,
                arn,
                encode(&body)?,
                request.catalog.next_sequence(tx)?
            ],
        )?)
    }
}
struct Event<'a> {
    arn: &'a str,
    now: &'a str,
    changes: &'a Fields,
}

impl Request<'_> {
    pub(super) fn record(
        &self,
        tx: &Transaction<'_>,
        op: &str,
        arn: &str,
        input: &Value,
        fresh_uuid: impl FnOnce() -> Result<String>,
    ) -> Result<Value> {
        let found = Record::load(tx, arn)?;
        if op == "DeleteIncidentRecord" {
            if let Some(row) = found {
                row.remove(tx)?
            }
            return Ok(Value::Null);
        }
        let mut row = found.ok_or(Error::ResourceNotFoundException)?;
        if op == "GetIncidentRecord" {
            return row.view();
        }
        let now = timestamp(self.now_ms)?;
        let changes = row.apply(input, self.principal, &now)?;
        one(tx.execute(
            "UPDATE aws_catalog_resources SET document=?,generation=generation+1
         WHERE service='ssm-incidents' AND region='aws-global' AND kind='incidentRecord'
         AND parent='' AND id=? AND seq=? AND generation=?",
            params![encode(&row.doc)?, row.id, row.seq, row.generation],
        )?)?;
        if !changes.is_empty() {
            row.append_event(
                tx,
                &Event {
                    arn,
                    now: &timestamp(self.catalog.event_time_ms())?,
                    changes: &changes,
                },
                fresh_uuid,
                self,
            )?;
        }
        self.catalog.within_budget(tx)?;
        Ok(Value::Null)
    }
}

// The caller authorizes the parent ARN. Event IDs are scoped to that record.
pub(super) fn get_event(tx: &Transaction<'_>, arn: &str, id: &str) -> Result<Value> {
    let parent = Record::load(tx, arn)?.ok_or(Error::ResourceNotFoundException)?;
    let raw: String = tx
        .query_row(
            "SELECT document FROM aws_catalog_resources
         WHERE service='ssm-incidents' AND region='aws-global'
         AND kind='timelineEvent' AND parent=? AND id=?",
            params![parent.id, id],
            |r| r.get(0),
        )
        .optional()?
        .ok_or(Error::ResourceNotFoundException)?;
    let mut event: Fields = serde_json::from_str(&raw)?;
    if event.get("eventId").and_then(Value::as_str) != Some(id)
        || event.get("incidentRecordArn").and_then(Value::as_str) != Some(arn)
    {
        return Err(INTERNAL);
    }
    event.retain(|key, _| {
        matches!(
            key.as_str(),
            "eventId"
                | "incidentRecordArn"
                | "eventData"
                | "eventReferences"
                | "eventTime"
                | "eventUpdatedTime"
                | "eventType"
        )
    });
    for key in ["eventTime", "eventUpdatedTime"] {
        let value = event.get_mut(key).ok_or(INTERNAL)?;
        *value = seconds(value.as_str().ok_or(INTERNAL)?)?;
    }
    Ok(json!({"event":event}))
}
