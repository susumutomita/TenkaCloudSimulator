//! What Incident Manager would tell people or SNS topics, for the operator.
use crate::ssm_contacts::sink::{Message, messages};
use serde::Serialize;
use serde_json::Value;
use tenka_sim_aws_catalog::{
    attach::{plain, text},
    control::{Desk, Sink, Stop, answer},
    references::Result,
    store::read,
};

pub(crate) const SINK: Sink = Sink {
    prefix: "/_simulator/v1/incident-manager/sink/",
    last: "messages",
    serve,
};

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Kept {
    messages: Vec<Message>,
    notifications: Vec<Value>,
    alarm_actions: Vec<Value>,
}

fn serve(desk: &mut Desk<'_>, region: &str) -> std::result::Result<Vec<u8>, Stop> {
    answer(&Kept {
        messages: messages(desk, region)?,
        notifications: attempts(desk, region, "notification", "topicArn")?,
        alarm_actions: attempts(desk, region, "alarmAction", "alarmArn")?,
    })
}

/// The kept attempts whose ARN is of this Region, newest first.
fn attempts(desk: &Desk<'_>, region: &str, kind: &str, member: &str) -> Result<Vec<Value>> {
    read::list_kind(desk.db, "ssm-incidents", kind)?
        .iter()
        .rev()
        .filter(|attempt| text(&attempt.document, member).split(':').nth(3) == Some(region))
        .map(|attempt| plain(&attempt.document))
        .collect()
}
