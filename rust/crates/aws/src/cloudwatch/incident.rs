//! Atomic CloudWatch actions against the local Incident Manager catalog.
mod catalog;
mod contacts;
#[cfg(test)]
mod tests;
use super::{Result, internal};
use crate::{parameters::wire::encode, sns};
use catalog::Resource;
use rusqlite::Transaction;
use serde_json::{Value, json};
use tenka_sim_core::Host;

const SERVICE: &str = "ssm-incidents";
const GLOBAL: &str = "aws-global";
const WATCH: &str = "cloudwatch.amazonaws.com";
const PREFIX: &str = "arn:aws:ssm-incidents::000000000000:";

struct Context<'a, 'db> {
    tx: &'a Transaction<'db>,
    host: &'a dyn Host,
}

#[derive(Debug)]
enum Fault {
    Refused(String),
    Storage,
}
type Step<T> = std::result::Result<T, Fault>;
fn refused<T>(message: impl Into<String>) -> Step<T> {
    Err(Fault::Refused(message.into()))
}
impl From<rusqlite::Error> for Fault {
    fn from(_: rusqlite::Error) -> Self {
        Self::Storage
    }
}
impl From<sns::Error> for Fault {
    fn from(e: sns::Error) -> Self {
        if e.0 == "InternalError" {
            Self::Storage
        } else {
            Self::Refused(format!("{}: {}", e.0, e.1))
        }
    }
}

fn text(v: &Value) -> &str {
    v.as_str().unwrap_or_default()
}
fn list(v: &Value) -> &[Value] {
    v.as_array().map_or(&[], Vec::as_slice)
}

pub(super) fn start_incident(
    tx: &Transaction<'_>,
    host: &dyn Host,
    alarm_arn: &str,
    plan_arn: &str,
    before: usize,
) -> Result<()> {
    Context { tx, host }
        .start(alarm_arn, plan_arn, before)
        .map_err(|_| internal())
}

impl Context<'_, '_> {
    // Only a service refusal can be recorded and allow the surrounding write
    // to commit. SQL errors always abort the caller's transaction.
    fn attempt(&self, step: impl FnOnce() -> Step<String>) -> Step<(String, String)> {
        self.tx.execute_batch("SAVEPOINT delivery_step")?;
        let result = step();
        if result.is_err() {
            self.tx.execute_batch("ROLLBACK TO delivery_step")?;
        }
        self.tx.execute_batch("RELEASE delivery_step")?;
        match result {
            Ok(value) => Ok((value, String::new())),
            Err(Fault::Refused(reason)) => Ok((String::new(), reason)),
            Err(e) => Err(e),
        }
    }

    fn start(&self, alarm: &str, plan: &str, before: usize) -> Step<()> {
        let (incident, reason) = if before >= 50 {
            (String::new(),"The simulator makes at most 50 starts of incidents for one request; this one was not made.".into())
        } else {
            self.attempt(|| self.open(alarm, plan))?
        };
        self.keep("alarmAction","",&format!("{PREFIX}alarm-action/"),
            json!({"alarmArn":alarm,"responsePlanArn":plan,"incidentRecordArn":incident,"failure":reason,"at":self.now()?}))
    }

    fn open(&self, alarm: &str, arn: &str) -> Step<String> {
        let Some(plan) = self
            .find(SERVICE, arn)?
            .filter(|p| p.region == GLOBAL && p.kind == "responsePlan")
        else {
            return refused(format!("The response plan {arn} does not exist."));
        };
        if self
            .rows(
                "service=? AND region=? AND kind='replicationSet' AND parent=''",
                [SERVICE, GLOBAL],
            )?
            .is_empty()
        {
            return refused(
                "Incident Manager needs a replication set; create one with CreateReplicationSet first.",
            );
        }
        let template = &plan.doc["incidentTemplate"];
        let id = self.id()?;
        let key = text(&template["dedupeString"]);
        let shared = !key.is_empty();
        let dedupe = if shared { key } else { alarm };
        if !dedupe.is_empty() {
            for row in self.rows("service=? AND region=? AND kind='incidentRecord' AND json_extract(document,'$.dedupeString')=?",[SERVICE,GLOBAL,dedupe])?{
                if row.doc["status"]=="OPEN"&&(shared||row.doc["simulatorResponsePlan"]==plan.arn){return Ok(row.arn);}
            }
        }
        let arn = format!("{PREFIX}incident-record/{}/{id}", plan.name);
        let now = self.now()?;
        let mut source = json!({"createdBy":WATCH,"invokedBy":WATCH,"source":"aws.cloudwatch"});
        if !alarm.is_empty() {
            source["resourceArn"] = alarm.into();
        }
        let mut doc = json!({"arn":arn,"title":template["title"],"impact":template["impact"],"status":"OPEN","creationTime":now,"lastModifiedTime":now,
            "lastModifiedBy":WATCH,"dedupeString":if dedupe.is_empty(){&id}else{dedupe},"incidentRecordSource":source,"simulatorResponsePlan":plan.arn});
        for k in ["summary", "notificationTargets"] {
            if let Some(v) = template.get(k) {
                doc[k] = v.clone();
            }
        }
        if !plan.doc["chatChannel"]["chatbotSns"].is_null() {
            doc["chatChannel"] = plan.doc["chatChannel"].clone();
        }
        let mut record = Resource::child("incidentRecord", "", id, arn, doc);
        if let Some(tags) = template["incidentTags"].as_object() {
            record.tags = tags
                .iter()
                .map(|(k, v)| (k.clone(), text(v).into()))
                .collect();
        }
        self.insert(SERVICE, &record, self.next()?)?;
        if self
            .rows(
                "service=? AND region=? AND kind='relatedItem' AND parent=?",
                [SERVICE, GLOBAL, &record.id],
            )?
            .len()
            > 50
        {
            return refused("An incident holds at most 50 related items.");
        }
        self.event(&record, "Custom Event", json!("Incident Started"))?;
        for action in list(&plan.doc["actions"]) {
            self.event(&record,"SSM Automation Execution Start Failure for Incident",json!({"documentName":action["ssmAutomation"]["documentName"],
                "reason":"The simulator has no AWS Systems Manager Automation; the runbook was not run."}))?;
        }
        self.engage(&plan, &record)?;
        self.within_budget()?;
        self.notify(&record)?;
        Ok(record.arn)
    }

    fn notify(&self, record: &Resource) -> Step<()> {
        const PUBLISHER: &str = "ssm-incidents.amazonaws.com";
        let doc = &record.doc;
        let mut topics = Vec::new();
        for arn in list(&doc["chatChannel"]["chatbotSns"])
            .iter()
            .map(text)
            .chain(
                list(&doc["notificationTargets"])
                    .iter()
                    .map(|v| text(&v["snsTopicArn"])),
            )
        {
            if !arn.is_empty() && !topics.contains(&arn) {
                topics.push(arn);
            }
        }
        let body = encode(
            &json!({"source":"aws.ssm-incidents","event":"Incident started","incidentRecordArn":record.arn,"title":doc["title"],
            "impact":doc["impact"],"status":doc["status"],"time":doc["lastModifiedTime"]}),
        );
        for arn in topics {
            let (id, reason) = self.attempt(|| {
                if !sns::policy::grant(self.tx, arn, PUBLISHER)?.1 {
                    return refused(format!(
                        "The topic policy does not allow {PUBLISHER} to publish (SNS:Publish)."
                    ));
                }
                let topic = sns::store::get_topic(self.tx, arn)?;
                Ok(sns::store::publish_queues(
                    self.tx,
                    self.host,
                    &topic,
                    &body,
                    "",
                    &mut |_| Ok(()),
                )?)
            })?;
            self.keep("notification",&record.id,&format!("{}/notification/",record.arn),
                json!({"incidentRecordArn":record.arn,"topicArn":arn,"event":"Incident started","messageId":id,"failure":reason,"at":self.now()?}))?;
        }
        Ok(())
    }
}
