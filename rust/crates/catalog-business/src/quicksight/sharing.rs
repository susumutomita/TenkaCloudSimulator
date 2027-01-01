//! Group grants and search use the same transaction as the dashboard.
use super::metadata::{get, paging, string};
use super::*;
use std::collections::{BTreeMap, BTreeSet};
use tenka_sim_aws_catalog::handover::quote;
pub(super) type Grants = BTreeMap<String, BTreeSet<String>>;
fn entries<'a>(input: &'a Fields, key: &str) -> impl Iterator<Item = &'a Fields> {
    let items = match input.get(key) {
        Some(Raw::Array(v)) => v.as_slice(),
        _ => &[],
    };
    items.iter().filter_map(|x| match x {
        Raw::Object(f) => Some(f),
        _ => None,
    })
}
pub(super) fn apply(input: &Fields, key: &str, grants: &mut Grants) -> Result<()> {
    for item in entries(input, key) {
        let principal = text(item, "Principal").ok_or_else(internal)?;
        let Some(Raw::Array(actions)) = item.get("Actions") else {
            return Err(internal().into());
        };
        let set = grants.entry(principal.to_owned()).or_default();
        for a in actions {
            let Raw::String(a) = a else {
                return Err(internal().into());
            };
            if !a.strip_prefix("quicksight:").is_some_and(|s| {
                (1..=128).contains(&s.len()) && s.bytes().all(|b| b.is_ascii_alphabetic())
            }) {
                return Err(invalid(format!(
                    "Action {} is not a quicksight: action.",
                    quote(a)
                )));
            }
            if key == "RevokePermissions" {
                set.remove(a);
            } else {
                set.insert(a.clone());
            }
        }
        if set.len() > 20 {
            return Err(invalid("A principal holds at most 20 actions."));
        }
        if set.is_empty() {
            grants.remove(principal);
        }
    }
    if grants.len() > 64 {
        return Err(failure(
            "limit",
            "LimitExceededException",
            "A dashboard is shared with at most 64 principals.",
        ));
    }
    Ok(())
}
fn kind(p: &str) -> Option<&str> {
    let mut arn = p.strip_prefix("arn:aws:quicksight:")?.splitn(3, ':');
    let region = arn.next()?;
    let account = arn.next()?;
    if region.is_empty()
        || !region
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
        || account.len() != 12
        || !account.bytes().all(|b| b.is_ascii_digit())
    {
        return None;
    }
    Some(arn.next()?.split_once('/')?.0)
}
pub(super) fn check(db: &Connection, region: &str, g: &Grants) -> Result<()> {
    for p in g.keys() {
        match kind(p) {
            Some("group") => (),
            Some("user" | "namespace") => {
                return Err(invalid(format!(
                    "Principal {p} is not supported: the simulator shares dashboards with groups only and has no users."
                )));
            }
            _ => {
                return Err(invalid(format!(
                    "Principal {p} is not a Quick Sight user, group or namespace ARN."
                )));
            }
        }
        let exists: bool = db
            .query_row(
                "SELECT EXISTS(SELECT 1 FROM aws_qs_groups WHERE arn=? AND region=?)",
                params![p, region],
                |r| r.get(0),
            )
            .map_err(store::Error::from)?;
        if !exists {
            return Err(missing(format!(
                "Group {p} was not found in this account and Region."
            )));
        }
    }
    Ok(())
}
pub(super) fn save(tx: &rusqlite::Transaction, arn: &str, g: &Grants) -> Result<()> {
    tx.execute(
        "DELETE FROM aws_qs_dashboard_grants WHERE dashboard=?",
        [arn],
    )
    .map_err(store::Error::from)?;
    for (p, set) in g {
        let actions = serde_json::to_string(set).map_err(|_| internal())?;
        write::exactly_one(tx.execute(
            "INSERT INTO aws_qs_dashboard_grants(dashboard,principal,actions) VALUES(?,?,?)",
            params![arn, p, actions],
        ))?;
    }
    Ok(())
}
fn read(db: &Connection, arn: &str) -> Result<Grants> {
    let mut stmt = db
        .prepare("SELECT principal,actions FROM aws_qs_dashboard_grants WHERE dashboard=?")
        .map_err(store::Error::from)?;
    let mut rows = stmt.query([arn]).map_err(store::Error::from)?;
    let mut g = Grants::new();
    while let Some(r) = rows.next().map_err(store::Error::from)? {
        let actions: BTreeSet<String> =
            serde_json::from_str(&string(r, 1)?).map_err(|_| internal())?;
        if actions.is_empty() {
            return Err(internal().into());
        }
        g.insert(string(r, 0)?, actions);
    }
    Ok(g)
}
pub(super) fn permissions(q: &mut Lookup, arn: &str, id: &str) -> Result<Fields> {
    let update = q.call.name == "UpdateDashboardPermissions";
    let mut added = Grants::new();
    if update {
        for k in ["GrantLinkPermissions", "RevokeLinkPermissions"] {
            if q.input.contains_key(k) {
                return Err(invalid(format!(
                    "{k} is not supported by the simulator: the simulator keeps no shareable links."
                )));
            }
        }
        let names: BTreeSet<_> = entries(q.input, "GrantPermissions")
            .filter_map(|i| text(i, "Principal"))
            .collect();
        for p in entries(q.input, "RevokePermissions").filter_map(|i| text(i, "Principal")) {
            if names.contains(p) {
                return Err(invalid(format!(
                    "Principal {p} is both granted and revoked in one request."
                )));
            }
        }
        apply(q.input, "GrantPermissions", &mut added)?;
        apply(q.input, "RevokePermissions", &mut Grants::new())?;
    }
    q.auth.authorize(arn)?;
    let grants = if update {
        let tx = mutation::begin(q.call.request, q.db)?;
        dashboard::load(q, &tx, arn, id)?;
        let mut g = read(&tx, arn)?;
        check(&tx, &q.call.region, &added)?;
        apply(q.input, "GrantPermissions", &mut g)?;
        apply(q.input, "RevokePermissions", &mut g)?;
        save(&tx, arn, &g)?;
        mutation::commit(q.call.request, tx)?;
        g
    } else {
        dashboard::load(q, q.db, arn, id)?;
        read(q.db, arn)?
    };
    let list: Vec<_> = grants
        .iter()
        .map(|(p, a)| json!({"Principal": p, "Actions": a }))
        .collect();
    fields(json!({"DashboardId": id, "DashboardArn": arn, "Permissions": list }))
}
enum Filter<'a> {
    All,
    Name(&'a str),
    Viewer(&'a str),
    Owner(&'a str, bool),
}
impl<'a> Filter<'a> {
    fn parse(input: &'a Fields) -> Result<Self> {
        let f = entries(input, "Filters")
            .next()
            .ok_or_else(|| invalid("The filter needs a Name."))?;
        let value = text(f, "Value").unwrap_or_default();
        match text(f, "Name").unwrap_or_default() {
            "DASHBOARD_NAME" => Ok(Self::Name(value)),
            "" => Err(invalid("The filter needs a Name.")),
            "QUICKSIGHT_USER" => Err(invalid(
                "QUICKSIGHT_USER is not supported: the simulator has no users.",
            )),
            _ if text(f, "Operator") != Some("StringEquals") => Err(invalid(
                "StringLike only supports the DASHBOARD_NAME filter.",
            )),
            "QUICKSIGHT_VIEWER_OR_OWNER" | "DIRECT_QUICKSIGHT_VIEWER_OR_OWNER" => {
                Ok(Self::Viewer(value))
            }
            "QUICKSIGHT_OWNER" | "DIRECT_QUICKSIGHT_OWNER" => Ok(Self::Owner(value, false)),
            _ => Ok(Self::Owner(value, true)),
        }
    }
    fn matches(&self, name: &str, g: &Grants) -> bool {
        const OWNER: &str = "quicksight:UpdateDashboardPermissions";
        match *self {
            Self::All => true,
            Self::Name(s) => name.contains(s),
            Self::Viewer(p) => g.contains_key(p),
            Self::Owner(p, sole) => {
                g.get(p).is_some_and(|a| a.contains(OWNER))
                    && (!sole || g.values().filter(|a| a.contains(OWNER)).count() == 1)
            }
        }
    }
}
pub(super) fn list(q: &mut Lookup) -> Result<Fields> {
    let filter = if q.call.name == "SearchDashboards" {
        Filter::parse(q.input)?
    } else {
        Filter::All
    };
    let (limit, after) = paging(q, "")?;
    q.auth.authorize("*")?;
    let tx = q.db.unchecked_transaction().map_err(store::Error::from)?;
    let mut stmt = tx.prepare("SELECT seq,arn,id,name,published,created_ms,updated_ms,published_ms FROM aws_qs_dashboards WHERE region=? AND seq>? ORDER BY seq").map_err(store::Error::from)?;
    let mut rows = stmt
        .query(params![q.call.region, after])
        .map_err(store::Error::from)?;
    let mut items = Vec::new();
    let mut last = 0;
    let mut out = json!({});
    while let Some(r) = rows.next().map_err(store::Error::from)? {
        let arn = string(r, 1)?;
        let name = string(r, 3)?;
        if !filter.matches(&name, &read(&tx, &arn)?) {
            continue;
        }
        if items.len() == limit as usize {
            out["NextToken"] = json!(page::page_token(q.call.name, &q.call.region, "", last));
            break;
        }
        items.push(json!({"Arn": arn, "DashboardId": string(r, 2)?, "Name": name, "PublishedVersionNumber": get::<i64>(r, 4)?, "CreatedTime": stamp(get(r, 5)?)?, "LastUpdatedTime": stamp(get(r, 6)?)?, "LastPublishedTime": stamp(get(r, 7)?)?}));
        last = get(r, 0)?;
    }
    out["DashboardSummaryList"] = Value::Array(items);
    fields(out)
}
