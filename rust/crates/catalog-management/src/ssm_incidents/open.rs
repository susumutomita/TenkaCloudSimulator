//! How an incident begins: in one transaction it opens the record of a
//! response plan, engages the contacts of the plan and publishes on its topics.
use super::{
    EVENT, GLOBAL, MODEL, NOTICE, PLAN, RECORD, array, commit, document, insert, object, printed,
    row, sets, string, timeline::EVENTS,
};
use crate::{
    seal::{Seal, TOKEN},
    ssm_contacts::engage,
};
use rusqlite::{Transaction, params};
use tenka_sim_aws_catalog::{
    attach::{self, Alone, Input, Platform, fault, internal, text},
    dispatch::Fields,
    generate::{Entropy, Generator},
    lookup::Lookup,
    project::Projection,
    raw::{Raw, encode},
    references::Result,
    store::{Row, read, write},
    value::{Failure, stamp},
};
use time::OffsetDateTime;

const SOURCE: &str = "aws.ssm-incidents.custom";
/// The type that the AWS CLI reference shows for a runbook that did not run.
const NOT_STARTED: &str = "SSM Automation Execution Start Failure for Incident";
/// A type of the simulator: AWS documents none for a contact that could not
/// be engaged.
const NOT_ENGAGED: &str = "Simulator Engagement Start Failure";
/// The attempts to publish that the simulator keeps per incident.
const NOTICES: i64 = 100;
/// The plan of a record, for an incident that absorbs later starts.
const OF_PLAN: &str = "simulatorResponsePlan";

pub(super) struct Desk<'a, 'd> {
    pub tx: &'a Transaction<'d>,
    account: &'a str,
    now: OffsetDateTime,
    entropy: &'a mut dyn Entropy,
    platform: &'a dyn Platform,
}

pub(super) fn desk<'a, 'd>(
    q: &'a mut Lookup<'_, '_, '_, '_>,
    tx: &'a Transaction<'d>,
) -> Desk<'a, 'd> {
    Desk {
        tx,
        account: q.env.account,
        now: q.env.now,
        entropy: &mut *q.env.entropy,
        platform: q.rds.platform.unwrap_or(&Alone),
    }
}

/// What the request says about the incident that it starts.
struct Cause<'a> {
    by: &'a str,
    source: &'a str,
    trigger: &'a str,
    related: Vec<&'a Fields>,
    /// The contacts that the caller may engage.
    engaged: Vec<String>,
    input: &'a Fields,
    token: Seal,
}

/// The contacts and escalation plans of a response plan, each once.
fn engagements(plan: &Row) -> Vec<String> {
    let mut arns = Vec::new();
    for arn in array(&plan.document, "engagements") {
        let arn = printed(Some(arn));
        if !arns.contains(&arn) {
            arns.push(arn);
        }
    }
    arns
}

pub(super) fn start(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = text(q.input, "responsePlanArn");
    q.auth.authorize(arn)?;
    let none = Fields::new();
    let (source, details) = match object(q.input, "triggerDetails") {
        Some(details) => (text(details, "source"), details),
        None => (SOURCE, &none),
    };
    let plan = row(q.db, PLAN, arn)?;
    // Incident Manager engages with the permissions of the caller, who needs
    // both.
    let engaged = engagements(&plan);
    for contact in &engaged {
        q.auth.action("ssm-contacts:StartEngagement", contact)?;
    }
    let cause = Cause {
        by: q.call.principal,
        source,
        trigger: text(details, "triggerArn"),
        related: array(q.input, "relatedItems")
            .iter()
            .filter_map(|item| match item {
                Raw::Object(item) => Some(item),
                _ => None,
            })
            .collect(),
        engaged,
        input: q.input,
        token: Seal::of(input, "clientToken")?,
    };
    let incident = commit(q, |q, tx| desk(q, tx).open(arn, &cause))?;
    Ok(document([("incidentRecordArn", string(incident))]))
}

impl Desk<'_, '_> {
    pub(super) fn issue(&mut self, format: &str) -> Result<String> {
        Generator::parse(format)
            .and_then(|generator| generator.issue("", self.entropy))
            .map_err(|_| internal().into())
    }

    /// Start the incident of a response plan, or return the open incident that
    /// absorbs the start.
    fn open(&mut self, plan: &str, cause: &Cause<'_>) -> Result<String> {
        let plan = row(self.tx, PLAN, plan)?;
        if sets::current(self.tx)?.is_none() {
            return Err(attach::missing("Incident Manager needs a replication set; create one with CreateReplicationSet first.").into());
        }
        if let Some(token) = cause.token.token()
            && let Some(same) = cause.token.replay(self.having(TOKEN, token)?)?
        {
            return Ok(same.arn);
        }
        let none = Fields::new();
        let template = object(&plan.document, "incidentTemplate").unwrap_or(&none);
        let id = self.issue("uuid")?;
        // A string of the template also absorbs the starts of other plans.
        let mut dedupe = text(template, "dedupeString");
        if dedupe.is_empty() {
            dedupe = &id;
        } else if let Some(same) = self
            .having("dedupeString", dedupe)?
            .into_iter()
            .find(|record| text(&record.document, "status") == "OPEN")
        {
            return Ok(same.arn);
        }
        let arn = format!(
            "arn:aws:ssm-incidents::{}:incident-record/{}/{id}",
            self.account, plan.name
        );
        let mut record = opened(
            &plan,
            template,
            cause,
            &arn,
            dedupe,
            &stamp::format(self.now),
        );
        cause.token.mark(&mut record);
        let tags = object(template, "incidentTags").unwrap_or(&none);
        let incident = Row {
            kind: RECORD.into(),
            id,
            arn,
            document: record,
            tags: tags
                .keys()
                .map(|key| (key.clone(), text(tags, key).into()))
                .collect(),
            ..Row::default()
        };
        insert(self.tx, incident.clone())?;
        self.relate(&incident, &cause.related)?;
        self.event(&incident, "Custom Event", &string("Incident Started"))?;
        for action in array(&plan.document, "actions") {
            let name = match action {
                Raw::Object(action) => object(action, "ssmAutomation")
                    .and_then(|automation| automation.get("documentName").cloned()),
                _ => None,
            };
            let data = document([
                ("documentName", name.unwrap_or(Raw::Null)),
                (
                    "reason",
                    string(
                        "The simulator has no AWS Systems Manager Automation; the runbook was not run.",
                    ),
                ),
            ]);
            self.event(&incident, NOT_STARTED, &Raw::Object(data))?;
        }
        self.engage(&plan, &incident, cause)?;
        // Once for the incident and its engagements.
        write::within_budget(self.tx)?;
        self.notify(&incident, "Incident started")?;
        Ok(incident.arn)
    }

    /// The incident records whose document has the value in a member. SQLite
    /// compares them without decoding every record here.
    fn having(&self, member: &str, value: &str) -> Result<Vec<Row>> {
        let ids = self
            .tx
            .prepare(&format!("SELECT id FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND json_extract(document,'$.{member}')=? ORDER BY seq"))?
            .query_map(params![MODEL, GLOBAL, RECORD, value], |row| row.get(0))?
            .collect::<rusqlite::Result<Vec<String>>>()?;
        ids.iter()
            .map(|id| Ok(read::find_by(self.tx, MODEL, GLOBAL, RECORD, "", id, "id")?))
            .collect()
    }

    /// Engage every contact of the plan, in the Region of its ARN. A contact
    /// that cannot be engaged does not stop the incident: the timeline tells
    /// the responders who was not.
    fn engage(&mut self, plan: &Row, incident: &Row, cause: &Cause<'_>) -> Result<()> {
        for arn in engagements(plan) {
            if !cause.engaged.contains(&arn) {
                return Err(fault("conflict", "", "The response plan changed while the request was authorized; retry the request.").into());
            }
            let message = message(incident, cause.by);
            let (_, refusal) = attempt(self.tx, || {
                engage::Desk {
                    tx: self.tx,
                    account: self.account,
                    now: self.now,
                    entropy: &mut *self.entropy,
                }
                .page(&arn, message)
            })?;
            if !refusal.is_empty() {
                let data = document([("contactArn", string(arn)), ("reason", string(refusal))]);
                self.event(incident, NOT_ENGAGED, &Raw::Object(data))?;
            }
        }
        Ok(())
    }

    /// Write an event of Incident Manager itself on the timeline. A full
    /// timeline drops it: the quota must not stop an update.
    pub(super) fn event(&mut self, incident: &Row, kind: &str, data: &Raw) -> Result<()> {
        let held = read::count_kind(self.tx, MODEL, GLOBAL, EVENT, &incident.id)?;
        if held >= EVENTS as i64 {
            return Ok(());
        }
        let id = self.issue("uuid")?;
        let now = stamp::format(self.now);
        insert(
            self.tx,
            Row {
                kind: EVENT.into(),
                parent: incident.id.clone(),
                arn: format!("{}/timeline-event/{id}", incident.arn),
                document: document([
                    ("eventId", string(&id)),
                    ("incidentRecordArn", string(&incident.arn)),
                    ("eventData", string(json(data)?)),
                    ("eventType", string(kind)),
                    ("eventTime", string(&now)),
                    ("eventUpdatedTime", string(now)),
                    ("eventReferences", Raw::Array(Vec::new())),
                ]),
                id,
                ..Row::default()
            },
        )
    }

    /// Publish a change on the topics of the chat channel and the notification
    /// targets. A topic that refuses does not undo the change: the attempt is
    /// kept with its reason.
    pub(super) fn notify(&mut self, incident: &Row, what: &str) -> Result<()> {
        let record = &incident.document;
        let given = |member: &str| record.get(member).cloned().unwrap_or(Raw::Null);
        let body = json(&Raw::Object(document([
            ("source", string("aws.ssm-incidents")),
            ("event", string(what)),
            ("incidentRecordArn", string(&incident.arn)),
            ("title", given("title")),
            ("impact", given("impact")),
            ("status", given("status")),
            ("time", given("lastModifiedTime")),
        ])))?;
        for topic in topics(record) {
            let (id, refusal) = attempt(self.tx, || {
                Ok(self
                    .platform
                    .announce(self.tx, "ssm-incidents.amazonaws.com", topic, &body)?)
            })?;
            let notice = document([
                ("incidentRecordArn", string(&incident.arn)),
                ("topicArn", string(topic)),
                ("event", string(what)),
                ("messageId", string(id)),
                ("failure", string(refusal)),
                ("at", string(stamp::format(self.now))),
            ]);
            self.keep(incident, notice)?;
        }
        Ok(())
    }

    /// Keep an attempt and drop the oldest beyond the limit.
    fn keep(&mut self, incident: &Row, notice: Fields) -> Result<()> {
        let id = self.issue("uuid")?;
        insert(
            self.tx,
            Row {
                kind: NOTICE.into(),
                parent: incident.id.clone(),
                arn: format!("{}/notification/{id}", incident.arn),
                id,
                document: notice,
                ..Row::default()
            },
        )?;
        self.tx.execute(
            "DELETE FROM aws_catalog_resources WHERE service=?1 AND region=?2 AND kind=?3 AND parent=?4 AND seq NOT IN
 (SELECT seq FROM aws_catalog_resources WHERE service=?1 AND region=?2 AND kind=?3 AND parent=?4 ORDER BY seq DESC LIMIT ?5)",
            params![MODEL, GLOBAL, NOTICE, incident.id, NOTICES],
        )?;
        Ok(())
    }
}

/// The document of a new incident record.
fn opened(
    plan: &Row,
    template: &Fields,
    cause: &Cause<'_>,
    arn: &str,
    dedupe: &str,
    now: &str,
) -> Fields {
    let mut source = document([
        ("createdBy", string(cause.by)),
        ("source", string(cause.source)),
    ]);
    if !cause.trigger.is_empty() {
        source.insert("resourceArn".into(), string(cause.trigger));
    }
    let named = |member: &str| {
        let value = cause.input.get(member).or_else(|| template.get(member));
        value.cloned().unwrap_or(Raw::Null)
    };
    let mut record = document([
        ("arn", string(arn)),
        ("title", named("title")),
        ("impact", named("impact")),
        ("status", string("OPEN")),
        ("creationTime", string(now)),
        ("lastModifiedTime", string(now)),
        ("lastModifiedBy", string(cause.by)),
        ("dedupeString", string(dedupe)),
        ("incidentRecordSource", Raw::Object(source)),
        (OF_PLAN, string(&plan.arn)),
    ]);
    for member in ["summary", "notificationTargets"] {
        if let Some(value) = template.get(member) {
            record.insert(member.into(), value.clone());
        }
    }
    if let Some(channel) = object(&plan.document, "chatChannel")
        && channel.contains_key("chatbotSns")
    {
        record.insert("chatChannel".into(), Raw::Object(channel.clone()));
    }
    record
}

/// What an engaged contact reads. AWS does not document the text. An SMS
/// channel gets the public one, which names no details of the incident.
fn message(incident: &Row, by: &str) -> Fields {
    let title = text(&incident.document, "title");
    let impact = printed(incident.document.get("impact"));
    document([
        ("Sender", string(by)),
        ("IncidentId", string(&incident.arn)),
        ("Subject", string(format!("Incident: {title}"))),
        (
            "Content",
            string(format!(
                "Incident: {title}\nImpact: {impact}\nRecord: {}",
                incident.arn
            )),
        ),
        ("PublicSubject", string("Incident Manager")),
        (
            "PublicContent",
            string("You are engaged in an incident. Open Incident Manager for the details."),
        ),
    ])
}

/// The SNS topics that an incident names, each once.
fn topics(record: &Fields) -> Vec<&str> {
    let chat = object(record, "chatChannel").map_or(&[][..], |chat| array(chat, "chatbotSns"));
    let chat = chat.iter().map(|arn| match arn {
        Raw::String(arn) => arn.as_str(),
        _ => "",
    });
    let targets = array(record, "notificationTargets")
        .iter()
        .map(|target| match target {
            Raw::Object(target) => text(target, "snsTopicArn"),
            _ => "",
        });
    let mut topics = Vec::new();
    for arn in chat.chain(targets) {
        if !arn.is_empty() && !topics.contains(&arn) {
            topics.push(arn);
        }
    }
    topics
}

fn json(value: &Raw) -> Result<String> {
    let bytes = encode(value).map_err(Failure::from)?;
    String::from_utf8(bytes).map_err(|_| internal().into())
}

/// Run a step that a refusal undoes completely, and return the message of the
/// refusal. Only a failure of this process ends the transaction.
fn attempt<T: Default>(
    tx: &Transaction<'_>,
    step: impl FnOnce() -> Result<T>,
) -> Result<(T, String)> {
    tx.execute_batch("SAVEPOINT delivery_step")?;
    let done = match step().map_err(attach::refusal) {
        Ok(done) => (done, String::new()),
        Err(refusal) if refusal.fault.kind == "internal" => return Err(refusal.into()),
        Err(refusal) => {
            tx.execute_batch("ROLLBACK TO delivery_step")?;
            (T::default(), refusal.fault.message)
        }
    };
    tx.execute_batch("RELEASE delivery_step")?;
    Ok(done)
}
