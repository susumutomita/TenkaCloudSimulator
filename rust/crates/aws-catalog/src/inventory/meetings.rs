//! Regional Chime meeting definitions only. No media or attendee operations.
use super::*;
use crate::{
    generate::Generator,
    mutation,
    store::{replay, write},
};
use rusqlite::{Connection, OptionalExtension, params};
use std::sync::LazyLock;

pub(crate) const HOOKS: &[Attachment] = &[
    ("chime-sdk-meetings.CreateMeeting.check", Hook::Check(check)),
    (
        "chime-sdk-meetings.CreateMeeting.handle",
        Hook::Handle(create),
    ),
    (
        "chime-sdk-meetings.GetMeeting.handle",
        Hook::Handle(existing),
    ),
    (
        "chime-sdk-meetings.DeleteMeeting.handle",
        Hook::Handle(existing),
    ),
];

// MediaRegion is stored metadata. The control endpoint has a different list.
const MEDIA: &[&str] = &[
    "af-south-1",
    "ap-northeast-1",
    "ap-northeast-2",
    "ap-south-1",
    "ap-southeast-1",
    "ap-southeast-2",
    "ca-central-1",
    "eu-central-1",
    "eu-north-1",
    "eu-south-1",
    "eu-west-1",
    "eu-west-2",
    "eu-west-3",
    "sa-east-1",
    "us-east-1",
    "us-east-2",
    "us-west-1",
    "us-west-2",
];

fn bad(message: impl Into<String>) -> Failure {
    attach::fault("validation", "BadRequestException", message)
}

fn capacity(features: &Value) -> std::result::Result<i64, Failure> {
    let high = features["Video"]["MaxResolution"] == "FHD"
        || features["Content"]["MaxResolution"] == "UHD";
    let max = features["Attendee"]["MaxCount"]
        .as_i64()
        .unwrap_or(if high { 25 } else { 250 });
    if high && max > 25 {
        return Err(bad(
            "With FHD video or UHD content a meeting allows at most 25 attendees.",
        ));
    }
    Ok(max)
}

fn check(input: &mut Fields) -> attach::Checked {
    for (key, msg) in [
        (
            "Tags",
            "Tags are not supported here: the shared Amazon Chime SDK tag operations are served by the voice model only.",
        ),
        (
            "NotificationsConfiguration",
            "NotificationsConfiguration is not supported: the simulator delivers no meeting events to Lambda, SNS or SQS.",
        ),
        (
            "PrimaryMeetingId",
            "PrimaryMeetingId is not supported: the simulator has no media to replicate into a replica meeting.",
        ),
    ] {
        if input.contains_key(key) {
            return Err(bad(msg));
        }
    }
    if input.contains_key("MediaPlacementNetworkType")
        && text(input, "MediaPlacementNetworkType") != "Ipv4Only"
    {
        return Err(bad(
            "MediaPlacementNetworkType DualStack is not supported: the simulator returns no media placement.",
        ));
    }
    let region = text(input, "MediaRegion");
    if !MEDIA.contains(&region) {
        return Err(bad(format!(
            "MediaRegion {region:?} is not an available commercial media Region."
        )));
    }
    static EXTERNAL: LazyLock<regex::Regex> = LazyLock::new(|| {
        regex::Regex::new(r##"^[-_&@+=,(){}\[\]/«».:|'"#a-zA-Z0-9À-ÿ\t\n\x0c\r ]*$"##).unwrap()
    });
    for key in ["ExternalMeetingId", "MeetingHostId"] {
        let value = text(input, key);
        if !EXTERNAL.is_match(value) {
            return Err(bad(format!(
                "{key} contains characters outside the documented pattern."
            )));
        }
        if value
            .get(..4)
            .is_some_and(|p| p.eq_ignore_ascii_case("aws:"))
        {
            return Err(bad(format!(
                "{key} values that begin with aws: are reserved."
            )));
        }
    }
    if let Some(Raw::Object(features)) = input.get("MeetingFeatures") {
        capacity(&attach::plain(features).map_err(|_| attach::internal())?)?;
    }
    if let Some(Raw::Array(ids)) = input.get("TenantIds") {
        for id in ids {
            let Raw::String(value) = id else {
                return Err(attach::internal());
            };
            if !value
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || b"-_!@#$".contains(&b))
            {
                return Err(bad(
                    "TenantIds contain characters outside the documented pattern.",
                ));
            }
            if value.as_bytes().windows(4).any(|w| w == [w[0]; 4]) {
                return Err(bad(
                    "A TenantId must not repeat one character four times in a row.",
                ));
            }
        }
    }
    Ok(())
}

fn arn(q: &Lookup, id: &str) -> String {
    format!(
        "arn:aws:chime:{}:{}:meeting/{id}",
        q.call.region, q.env.account
    )
}

fn missing(id: &str) -> Failure {
    attach::fault(
        "notfound",
        "NotFoundException",
        format!("The meeting {id} does not exist."),
    )
}

fn get(q: &Lookup, db: &Connection, id: &str) -> Result<Fields> {
    let (external,host,media,features,tenants)=db.query_row(
        "SELECT external_id,host_id,media_region,features,tenants FROM aws_chime_meetings WHERE id=? AND region=?",
        params![id,q.call.region],
        |r|Ok((
            r.get::<_,String>(0)?,
            r.get::<_,Option<String>>(1)?,
            r.get::<_,String>(2)?,
            r.get::<_,String>(3)?,
            r.get::<_,String>(4)?,
        )),
    ).optional()?.ok_or_else(||missing(id))?;
    let features: serde_json::Map<String, Value> =
        serde_json::from_str(&features).map_err(|_| attach::internal())?;
    let tenants: Vec<String> = serde_json::from_str(&tenants).map_err(|_| attach::internal())?;
    let mut meeting = json!({"MeetingId":id,"MeetingArn":arn(q,id),"ExternalMeetingId":external,"MediaRegion":media});
    if let Some(host) = host {
        meeting["MeetingHostId"] = json!(host);
    }
    if !features.is_empty() {
        meeting["MeetingFeatures"] = Value::Object(features);
    }
    if !tenants.is_empty() {
        meeting["TenantIds"] = json!(tenants);
    }
    attach::reply(q, &json!({"Meeting":meeting}))
}

fn create(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    q.auth.authorize("*")?;
    let region = &q.call.region;
    let token = text(q.input, "ClientRequestToken");
    let fingerprint = store::fingerprint(input, &["ClientRequestToken"]).map_err(Failure::from)?;
    let now = q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64;
    let cutoff = now - replay::lifetime("chime-sdk-meetings", q.call.name) * 1000;
    let tx = mutation::begin(q.call.request, q.db)?;
    let prior = tx
        .query_row(
            "SELECT id,fingerprint FROM aws_chime_meetings
         WHERE region=? AND token=? AND created_ms>? ORDER BY created_ms DESC LIMIT 1",
            params![region, token, cutoff],
            |r| Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?)),
        )
        .optional()?;
    let id = if let Some((id, saved)) = prior {
        if saved != fingerprint {
            return Err(bad(
                "The ClientRequestToken already created a meeting with different parameters.",
            )
            .into());
        }
        id
    } else {
        let count: i64 = tx.query_row(
            "SELECT count(*) FROM aws_chime_meetings WHERE region=?",
            [region],
            |r| r.get(0),
        )?;
        if count >= 250 {
            return Err(attach::fault(
                "limit",
                "LimitExceededException",
                "The Region already has the maximum of 250 concurrent meetings.",
            )
            .into());
        }
        let id = Generator::parse("uuid")
            .and_then(|g| g.issue("", q.env.entropy))
            .map_err(|_| attach::internal())?;
        let mut doc = attach::plain(q.input)?;
        let features = doc
            .get_mut("MeetingFeatures")
            .map(Value::take)
            .unwrap_or_else(|| json!({}));
        let tenants = doc
            .get_mut("TenantIds")
            .map(Value::take)
            .unwrap_or_else(|| json!([]));
        write::exactly_one(tx.execute(
            "INSERT INTO aws_chime_meetings(id,region,external_id,host_id,media_region,features,tenants,max_attendees,token,fingerprint,created_ms)
             VALUES(?,?,?,?,?,?,?,?,?,?,?)",
            params![
                id,region,text(q.input,"ExternalMeetingId"),doc["MeetingHostId"].as_str(),
                text(q.input,"MediaRegion"),features.to_string(),tenants.to_string(),
                capacity(&features)?,token,fingerprint,now,
            ],
        ))?;
        id
    };
    let reply = get(q, &tx, &id)?;
    mutation::commit(q.call.request, tx)?;
    Ok(reply)
}

fn existing(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let id = text(q.input, "MeetingId");
    q.auth.authorize(&arn(q, id))?;
    if q.call.name == "GetMeeting" {
        return get(q, q.db, id);
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    // Restrict deletion to standalone records. Never cascade into attendees.
    let occupied:bool=tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_chime_meetings m JOIN aws_chime_attendees a ON a.meeting=m.id WHERE m.id=? AND m.region=?)",
        params![id,q.call.region],|r|r.get(0))?;
    if occupied {
        return Err(attach::fault(
            "unimplemented",
            "",
            "Meeting deletion with attendees is unavailable.",
        )
        .into());
    }
    if tx.execute(
        "DELETE FROM aws_chime_meetings WHERE id=? AND region=?",
        params![id, q.call.region],
    )? == 0
    {
        return Err(missing(id).into());
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}
