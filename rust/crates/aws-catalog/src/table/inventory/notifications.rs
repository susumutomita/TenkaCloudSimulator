//! Stored User Notifications settings. No channel associations or event delivery.
use super::{Attachment, Fields, Hook, Input, Lookup, Projection, Raw, Result, attach, page, read};
use crate::{
    raw::{self, Fault},
    references::Error,
    store,
    value::Canonical,
};
pub(crate) const HOOKS: &[Attachment] = &[
    (
        "notifications.GetNotificationEvent.handle",
        Hook::Handle(events),
    ),
    (
        "notifications.ListNotificationEvents.handle",
        Hook::Handle(events),
    ),
    (
        "notifications.CreateNotificationConfiguration.handle",
        Hook::Handle(run),
    ),
    (
        "notifications.CreateNotificationConfiguration.check",
        Hook::Check(aggregation),
    ),
    (
        "notifications.CreateNotificationConfiguration.authorizeResource",
        Hook::Target(|_, _| "*".into()),
    ),
    (
        "notifications.GetNotificationConfiguration.handle",
        Hook::Handle(run),
    ),
    (
        "notifications.ListNotificationConfigurations.handle",
        Hook::Handle(run),
    ),
    (
        "notifications.UpdateNotificationConfiguration.handle",
        Hook::Handle(run),
    ),
    (
        "notifications.UpdateNotificationConfiguration.check",
        Hook::Check(aggregation),
    ),
    (
        "notifications.DeleteNotificationConfiguration.handle",
        Hook::Handle(run),
    ),
    ("notifications.ListChannels.handle", Hook::Handle(run)),
    ("notifications.TagResource.handle", Hook::Handle(run)),
    ("notifications.UntagResource.handle", Hook::Handle(run)),
    (
        "notifications.ListTagsForResource.handle",
        Hook::Handle(run),
    ),
    (
        "notifications.ListTagsForResource.authorizeResource",
        Hook::Target(|_, _| "*".into()),
    ),
];
fn aggregation(fields: &mut Fields) -> attach::Checked {
    if attach::text(fields, "aggregationDuration") == "NONE"
        || fields.contains_key("arn") && !fields.contains_key("aggregationDuration")
    {
        return Ok(());
    }
    Err(Fault::invalid(
        "The simulator does not aggregate notifications; aggregationDuration must be NONE.",
    )
    .into())
}
fn run(q: &mut Lookup, input: &Input, out: &mut Projection) -> Result<Fields> {
    let result = match q.call.name {
        "ListChannels" => channels(q, input),
        "ListNotificationConfigurations" => configurations(q, input),
        "GetNotificationConfiguration" => get(q, input, out),
        _ => attach::generic(q, input, out),
    };
    result.map_err(|e| {
        let Error::Modeled(mut f) = e else { return e };
        if matches!(f.fault.kind.as_str(), "notfound" | "limit" | "conflict") {
            let key = if q.call.name == "ListChannels" {
                "notificationConfigurationArn"
            } else {
                "arn"
            };
            if let Some(id) = q.input.get(key) {
                f.fields
                    .entry("resourceId".into())
                    .or_insert_with(|| id.clone());
            }
            f.fields
                .entry("resourceType".into())
                .or_insert_with(|| Raw::String("NotificationConfiguration".into()));
        }
        Error::Modeled(f)
    })
}

// When a rule depends on the runtime's configured Regions, stay unavailable
// instead of claiming that delivery is active or inactive.
fn status(q: &Lookup, arn: &str, aggregation: &str) -> Result<Raw> {
    if aggregation=="NONE" && q.db.query_row("SELECT EXISTS(SELECT 1 FROM aws_notifications_rules WHERE config=? AND source='aws.codecommit' AND event_type='CodeCommit Repository State Change')",[arn],|row|row.get::<_,bool>(0))?{
    return Err(attach::fault("unimplemented","","Notification status requires the configured event Regions.").into());
 }
    Ok(Raw::String("INACTIVE".into()))
}
fn get(q: &mut Lookup, input: &Input, out: &mut Projection) -> Result<Fields> {
    let mut reply = attach::generic(q, input, out)?;
    let state = status(
        q,
        attach::text(q.input, "arn"),
        attach::text(&reply, "aggregationDuration"),
    )?;
    reply.insert("status".into(), state);
    Ok(reply)
}

fn cursor(q: &Lookup, input: &Input, scope: &str) -> Result<(usize, Option<i64>)> {
    let limit = match input.get("maxResults") {
        Some(Canonical::Integer(n)) => *n as usize,
        _ => 20,
    };
    let after = match q.input.get("nextToken") {
        Some(Raw::String(token)) => Some(
            page::page_after(token, q.call.name, &q.call.caller_region, scope).ok_or_else(
                || {
                    crate::value::Failure::from(Fault::invalid(
                        "The nextToken is not valid for this request.",
                    ))
                },
            )?,
        ),
        _ => None,
    };
    Ok((limit, after))
}
fn answer(
    q: &Lookup,
    member: &str,
    scope: &str,
    limit: usize,
    mut items: Vec<(i64, Raw)>,
) -> Result<Fields> {
    let mut reply = Fields::new();
    if items.len() > limit && limit > 0 {
        items.truncate(limit);
        reply.insert(
            "nextToken".into(),
            Raw::String(page::page_token(
                q.call.name,
                &q.call.caller_region,
                scope,
                items[limit - 1].0,
            )),
        );
    }
    reply.insert(
        member.into(),
        Raw::Array(items.into_iter().map(|(_, v)| v).collect()),
    );
    attach::output(q, reply)
}

fn channels(q: &mut Lookup, input: &Input) -> Result<Fields> {
    let arn = attach::text(q.input, "notificationConfigurationArn");
    q.auth.authorize(arn)?;
    let (limit, after) = cursor(q, input, arn)?;
    match read::find_arn(q.db, "notifications", arn) {
        Ok(row) if row.kind == "notificationConfiguration" => {}
        Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(attach::missing(format!(
                "Notification configuration {arn} does not exist."
            ))
            .into());
        }
        Err(e) => return Err(e.into()),
    }
    let mut stmt = q.db.prepare(
        "SELECT seq,channel FROM aws_notifications_channels WHERE config=? AND seq>? ORDER BY seq",
    )?;
    let rows = stmt
        .query_map(rusqlite::params![arn, after.unwrap_or(-1)], |r| {
            Ok((r.get(0)?, Raw::String(r.get(1)?)))
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    answer(q, "channels", arn, limit, rows)
}

fn configurations(q: &mut Lookup, input: &Input) -> Result<Fields> {
    q.auth.authorize("*")?;
    let filters = ["eventRuleSource", "channelArn", "status", "subtype"]
        .map(|key| q.input.get(key).cloned().unwrap_or(Raw::Null));
    let scope = String::from_utf8(
        raw::encode(&Raw::Array(filters.to_vec())).map_err(crate::value::Failure::from)?,
    )
    .map_err(|_| attach::internal())?;
    let (limit, after) = cursor(q, input, &scope)?;
    let mut items = Vec::new();
    for mut row in read::list(
        q.db,
        "notifications",
        &q.call.region,
        "notificationConfiguration",
        "",
    )?
    .into_iter()
    .rev()
    {
        if after.is_some_and(|seq| row.seq >= seq) {
            continue;
        }
        let state = status(
            q,
            &row.arn,
            attach::text(&row.document, "aggregationDuration"),
        )?;
        row.document.insert("status".into(), state);
        if ["status", "subtype"]
            .iter()
            .any(|&key| q.input.contains_key(key) && q.input.get(key) != row.document.get(key))
        {
            continue;
        }
        if let Some(Raw::String(source)) = q.input.get("eventRuleSource")
            && !q.db.query_row(
                "SELECT EXISTS(SELECT 1 FROM aws_notifications_rules WHERE config=? AND source=?)",
                [&row.arn, source],
                |r| r.get::<_, bool>(0),
            )?
        {
            continue;
        }
        if let Some(Raw::String(channel))=q.input.get("channelArn") && !q.db.query_row("SELECT EXISTS(SELECT 1 FROM aws_notifications_channels WHERE config=? AND channel=?)",[&row.arn,channel],|r|r.get::<_,bool>(0))?{continue;}
        items.push((row.seq, Raw::Object(row.document)));
    }
    answer(q, "notificationConfigurations", &scope, limit, items)
}

fn events(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    use serde_json::{Value, json};
    let arn = attach::text(q.input, "arn");
    let get = q.call.name == "GetNotificationEvent";
    q.auth.authorize(if get { arn } else { "*" })?;
    if q.input.contains_key("locale") && attach::text(q.input, "locale") != "en_US" {
        return Err(crate::value::Failure::from(Fault::invalid(
            "The simulator renders notifications only in en_US.",
        ))
        .into());
    }
    let time = |key: &str| match input.get(key) {
        Some(Canonical::Timestamp(t)) => Some(t.unix_timestamp_nanos()),
        _ => None,
    };
    let start = time("startTime");
    let end = time("endTime");
    if matches!((start,end),(Some(a),Some(b)) if a>b) {
        return Err(crate::value::Failure::from(Fault::invalid(
            "endTime must not be earlier than startTime.",
        ))
        .into());
    }
    let mut filters = [
        "source",
        "includeChildEvents",
        "aggregateNotificationEventArn",
        "organizationalUnitId",
    ]
    .map(|k| q.input.get(k).cloned().unwrap_or(Raw::Null))
    .to_vec();
    filters.extend([start, end].map(|time| {
        time.map_or(Raw::Null, |ns| {
            Raw::Number(ns.div_euclid(1_000_000).to_string())
        })
    }));
    let scope =
        String::from_utf8(raw::encode(&Raw::Array(filters)).map_err(crate::value::Failure::from)?)
            .map_err(|_| attach::internal())?;
    let (limit, after) = cursor(q, input, &scope)?;
    let region = &q.call.caller_region;
    let cutoff = (q.env.now - time::Duration::days(90))
        .unix_timestamp_nanos()
        .div_euclid(1_000_000) as i64;
    let mut stmt=q.db.prepare("SELECT arn,config,created_ms,content,seq FROM aws_notifications_events WHERE region=? AND created_ms>? AND (?3='' OR arn=?3) ORDER BY seq DESC")?;
    let mut rows = stmt.query(rusqlite::params![region, cutoff, arn])?;
    let mut items = Vec::new();
    while let Some(row) = rows.next()? {
        let seq: i64 = row.get(4)?;
        let ms: i64 = row.get(2)?;
        let ns = i128::from(ms) * 1_000_000;
        if after.is_some_and(|n| seq >= n)
            || start.is_some_and(|t| ns < t)
            || end.is_some_and(|t| ns > t)
        {
            continue;
        }
        let content: Value =
            serde_json::from_str(&row.get::<_, String>(3)?).map_err(|_| attach::internal())?;
        let meta = &content["sourceEventMetadata"];
        if !meta.is_object() {
            return Err(attach::internal().into());
        }
        let created = crate::value::stamp::format(
            time::OffsetDateTime::from_unix_timestamp_nanos(ns).map_err(|_| attach::internal())?,
        );
        let mut item = json!({"arn":row.get::<_,String>(0)?,"notificationConfigurationArn":row.get::<_,String>(1)?,"creationTime":created});
        if get {
            item["content"] = content;
            return attach::reply(q, &item);
        }
        if q.input.contains_key("aggregateNotificationEventArn")
            || q.input.contains_key("organizationalUnitId")
            || q.input.contains_key("source") && meta["source"] != attach::text(q.input, "source")
        {
            continue;
        }
        item["relatedAccount"] = json!(q.env.account);
        item["aggregationEventType"] = content["aggregationEventType"].clone();
        item["notificationEvent"] = json!({"schemaVersion":content["schemaVersion"],"sourceEventMetadata":{"eventOriginRegion":meta["eventOriginRegion"],"source":meta["source"],"eventType":meta["eventType"]},"messageComponents":{"headline":content["textParts"]["headline"]["textByLocale"]["en_US"].as_str().unwrap_or_default()},"eventStatus":content["eventStatus"],"notificationType":content["notificationType"]});
        items.push((seq, Raw::Object(attach::document(&item)?)));
        if items.len() > limit {
            break;
        }
    }
    if get {
        let mut e = attach::missing(format!(
            "Notification event {arn} does not exist in {region}."
        ));
        e.fields
            .insert("resourceId".into(), Raw::String(arn.into()));
        e.fields.insert(
            "resourceType".into(),
            Raw::String("NotificationEvent".into()),
        );
        return Err(e.into());
    }
    answer(q, "notificationEvents", &scope, limit, items)
}
