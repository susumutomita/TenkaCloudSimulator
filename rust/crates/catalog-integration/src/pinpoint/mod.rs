//! Pinpoint project metadata. No channel configuration or delivery.
use tenka_sim_aws_catalog::{
    attach::{Attachment, Checked, Hook, Input, fault},
    dispatch::Fields,
    lookup::{Lookup, lookup_path},
    project::Projection,
    raw::Raw,
    references::Result,
    store::read,
    value::Failure,
};

pub(super) const HOOKS: &[Attachment] = &[
    ("pinpoint.CreateApp.check", Hook::Check(create)),
    ("pinpoint.GetApps.check", Hook::Check(text)),
    ("pinpoint.GetApps.handle", Hook::Handle(apps)),
];

fn bad(message: &str) -> Failure {
    fault("validation", "BadRequestException", message)
}

fn valid(s: &str) -> bool {
    !s.chars()
        .any(|c| c.is_control() && !matches!(c, '\t' | '\r' | '\n'))
}

fn valid_fields(fields: &Fields) -> bool {
    fields.iter().all(|(k, v)| valid(k) && valid_member(v))
}

fn valid_member(v: &Raw) -> bool {
    match v {
        Raw::Object(o) => valid_fields(o),
        Raw::Array(items) => items.iter().all(valid_member),
        Raw::String(s) => valid(s),
        _ => true,
    }
}

fn text(input: &mut Fields) -> Checked {
    if !valid_fields(input) {
        return Err(bad("Text members must not contain control characters."));
    }
    Ok(())
}

fn create(input: &mut Fields) -> Checked {
    text(input)?;
    if !matches!(
        lookup_path(input, "CreateApplicationRequest.tags"),
        None | Some(Raw::Null)
    ) {
        return Err(bad("Project tags are not supported by the simulator."));
    }
    Ok(())
}

fn apps(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    let limit = match q.input.get("PageSize") {
        Some(Raw::String(s)) => {
            s.parse::<i32>()
                .ok()
                .filter(|n| *n > 0)
                .ok_or_else(|| bad("PageSize must be a positive integer."))? as usize
        }
        _ => usize::MAX,
    };
    let after = match q.input.get("Token") {
        Some(Raw::String(s)) => s
            .parse::<i64>()
            .ok()
            .filter(|n| *n > 0 && n.to_string() == *s)
            .ok_or_else(|| bad("The pagination token is not valid."))?,
        _ => 0,
    };
    q.auth.authorize(&format!(
        "arn:aws:mobiletargeting:{}:{}:apps/*",
        q.env.region, q.env.account
    ))?;
    let rows = read::list(q.db, "pinpoint", q.env.region, "app", "")?;
    let mut items = Vec::new();
    let mut last = after;
    let mut page = Fields::new();
    for row in rows.into_iter().filter(|r| r.seq > after) {
        if items.len() == limit {
            page.insert("NextToken".into(), Raw::String(last.to_string()));
            break;
        }
        last = row.seq;
        let mut app = row.document;
        app.retain(|key, _| matches!(key.as_str(), "Arn" | "Id" | "Name" | "CreationDate"));
        items.push(Raw::Object(app));
    }
    page.insert("Item".into(), Raw::Array(items));
    Ok(Fields::from([(
        "ApplicationsResponse".into(),
        Raw::Object(page),
    )]))
}
