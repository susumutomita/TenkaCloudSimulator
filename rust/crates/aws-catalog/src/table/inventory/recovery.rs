//! Read the locally recorded control names and states. No routing changes.
use super::*;
use crate::{raw::Fault, value::Failure};
use rusqlite::OptionalExtension;
use serde_json::json;

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "route53-recovery-cluster.GetRoutingControlState.handle",
        Hook::Handle(get),
    ),
    (
        "route53-recovery-cluster.ListRoutingControls.handle",
        Hook::Handle(list),
    ),
];

fn valid_id(id: &str) -> bool {
    (1..=64).contains(&id.len()) && id.bytes().all(|b| b.is_ascii_alphanumeric())
}

fn check(arn: &str, member: &str, kind: &str) -> Result<()> {
    let valid = arn
        .strip_prefix("arn:aws:route53-recovery-control::")
        .and_then(|s| s.split_once(":controlpanel/"))
        .is_some_and(|(account, path)| {
            account.len() == 12
                && account.bytes().all(|b| b.is_ascii_digit())
                && match kind {
                    "controlpanel" => valid_id(path),
                    "routingcontrol" => path
                        .split_once("/routingcontrol/")
                        .is_some_and(|(panel, id)| valid_id(panel) && valid_id(id)),
                    _ => false,
                }
        });
    if !valid {
        return Err(Failure::from(Fault::invalid(format!("{member} must be a {kind} ARN of the form arn:aws:route53-recovery-control::<account>:..."))).into());
    }
    Ok(())
}

fn missing(kind: &str, arn: &str) -> Failure {
    let mut e = attach::fault("notfound", "", format!("The {kind} {arn} does not exist."));
    e.fields
        .insert("resourceId".into(), Raw::String(arn.into()));
    e.fields
        .insert("resourceType".into(), Raw::String(kind.into()));
    e
}

fn get(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    attach::only(q, &["RoutingControlArn"])?;
    let arn = attach::text(q.input, "RoutingControlArn");
    check(arn, "RoutingControlArn", "routingcontrol")?;
    q.auth.authorize(arn)?;
    let (name, state) =
        q.db.query_row(
            "SELECT name,state FROM aws_arc_routing_controls WHERE arn=?",
            [arn],
            |r| Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?)),
        )
        .optional()?
        .ok_or_else(|| missing("RoutingControl", arn))?;
    attach::reply(
        q,
        &json!({"RoutingControlArn":arn,"RoutingControlName":name,"RoutingControlState":state}),
    )
}

fn list(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    attach::only(q, &["ControlPanelArn", "MaxResults", "NextToken"])?;
    let panel = attach::text(q.input, "ControlPanelArn");
    if q.input.contains_key("ControlPanelArn") {
        check(panel, "ControlPanelArn", "controlpanel")?;
    }
    q.auth.authorize("*")?;
    let limit = match q.input.get("MaxResults") {
        Some(Raw::Number(n)) => n
            .parse::<usize>()
            .ok()
            .filter(|v| (1..=1000).contains(v))
            .ok_or_else(|| {
                Failure::from(Fault::invalid("MaxResults must be between 1 and 1000."))
            })?,
        _ => 500,
    };
    let call = q.call;
    let after = match q.input.get("NextToken") {
        Some(Raw::String(t)) => {
            page::page_after(t, call.name, &call.region, panel).ok_or_else(|| {
                attach::fault("token", "", "The NextToken is not valid for this request.")
            })?
        }
        _ => 0,
    };
    if !panel.is_empty()
        && !q.db.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_arc_control_panels WHERE arn=?)",
            [panel],
            |r| r.get::<_, bool>(0),
        )?
    {
        return Err(missing("ControlPanel", panel).into());
    }
    let mut query = q.db.prepare(
        "SELECT c.arn,c.name,c.state,c.seq,p.arn,p.name FROM aws_arc_routing_controls c
        JOIN aws_arc_control_panels p ON p.arn=c.panel_arn
        WHERE c.seq>?1 AND (?2='' OR p.arn=?2) ORDER BY c.seq LIMIT ?3",
    )?;
    let mut rows = query.query(rusqlite::params![after, panel, (limit + 1) as i64])?;
    let mut items = Vec::new();
    let mut out = json!({});
    let mut last = after;
    while let Some(row) = rows.next()? {
        if items.len() == limit {
            out["NextToken"] = page::page_token(call.name, &call.region, panel, last).into();
            break;
        }
        last = row.get(3)?;
        items.push(json!({
            "RoutingControlArn":row.get::<_,String>(0)?,
            "RoutingControlName":row.get::<_,String>(1)?,
            "RoutingControlState":row.get::<_,String>(2)?,
            "ControlPanelArn":row.get::<_,String>(4)?,
            "ControlPanelName":row.get::<_,String>(5)?,
            "Owner":q.env.account,
        }));
    }
    out["RoutingControls"] = Value::Array(items);
    attach::reply(q, &out)
}

// The simulated clock determines expiry. Reading leaves the stored shifts intact.
pub(crate) fn shifts(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    attach::only(
        q,
        &["resourceIdentifier", "status", "maxResults", "nextToken"],
    )?;
    q.auth.authorize("*")?;
    let call = q.call;
    let status = attach::text(q.input, "status");
    let resource = attach::text(q.input, "resourceIdentifier");
    let scope = format!("{status}\0{resource}");
    let limit = match q.input.get("maxResults") {
        Some(Raw::Number(n)) => n
            .parse::<usize>()
            .ok()
            .filter(|n| (1..=100).contains(n))
            .ok_or_else(|| {
                Failure::from(Fault::invalid("maxResults must be between 1 and 100."))
            })?,
        _ => 100,
    };
    let after = match q.input.get("nextToken") {
        Some(Raw::String(t)) => {
            page::page_after(t, call.name, &call.region, &scope).ok_or_else(|| {
                attach::fault(
                    "validation",
                    "ValidationException",
                    "Invalid pagination token for this request.",
                )
            })?
        }
        _ => 0,
    };
    let now = q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64;
    let mut query = q.db.prepare(
        "SELECT seq,id,resource,away_from,comment,started_ms,expires_ms,
        CASE WHEN canceled=1 THEN 'CANCELED' WHEN expires_ms<=?1 THEN 'EXPIRED' ELSE 'ACTIVE' END AS status
        FROM aws_arc_zonal_shifts WHERE region=?2 AND seq>?3 AND (?4='' OR status=?4)
        AND (?5='' OR resource=?5) ORDER BY seq LIMIT ?6",
    )?;
    let mut rows = query.query(rusqlite::params![
        now,
        call.region,
        after,
        status,
        resource,
        (limit + 1) as i64
    ])?;
    let mut items = Vec::new();
    let mut out = json!({});
    let mut last = after;
    while let Some(row) = rows.next()? {
        if items.len() == limit {
            out["nextToken"] = page::page_token(call.name, &call.region, &scope, last).into();
            break;
        }
        last = row.get(0)?;
        items.push(json!({
            "zonalShiftId":row.get::<_,String>(1)?,
            "resourceIdentifier":row.get::<_,String>(2)?,
            "awayFrom":row.get::<_,String>(3)?,
            "comment":row.get::<_,String>(4)?,
            "startTime":row.get::<_,i64>(5)? as f64 / 1000.,
            "expiryTime":row.get::<_,i64>(6)? as f64 / 1000.,
            "status":row.get::<_,String>(7)?,
            "appliedStatus":"APPLIED",
            "shiftType":"ZONAL_SHIFT",
        }));
    }
    out["items"] = Value::Array(items);
    attach::reply(q, &out)
}
