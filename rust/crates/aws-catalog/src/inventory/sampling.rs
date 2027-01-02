//! X-Ray sampling definitions only. Nothing samples or records traces.
use super::*;
use store::{Row, read, write};

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "xray.ListTagsForResource.check",
        Hook::Check(crate::table::inventory::xray_target),
    ),
    (
        "xray.TagResource.check",
        Hook::Check(crate::table::inventory::xray_target),
    ),
    (
        "xray.UntagResource.check",
        Hook::Check(crate::table::inventory::xray_target),
    ),
    ("xray.GetSamplingRules.handle", Hook::Handle(list)),
    ("xray.CreateSamplingRule.handle", Hook::Handle(create)),
    ("xray.UpdateSamplingRule.handle", Hook::Handle(change)),
    ("xray.DeleteSamplingRule.handle", Hook::Handle(change)),
];
fn invalid(s: impl Into<String>) -> Failure {
    crate::raw::Fault::invalid(s).into()
}
fn arn(q: &Lookup, name: &str) -> String {
    format!(
        "arn:aws:xray:{}:{}:sampling-rule/{name}",
        q.call.region, q.env.account
    )
}
fn row(q: &Lookup, name: &str, document: Fields) -> Row {
    Row {
        service: "xray".into(),
        region: q.call.region.clone(),
        kind: "samplingRule".into(),
        id: name.into(),
        name: name.into(),
        arn: arn(q, name),
        document,
        ..Row::default()
    }
}
fn default_rule(q: &Lookup) -> Result<Row> {
    let epoch = "1970-01-01T00:00:00Z";
    Ok(row(
        q,
        "Default",
        attach::document(
            &json!({"SamplingRule":{"RuleName":"Default","RuleARN":arn(q,"Default"),"ResourceARN":"*","Priority":10000,"FixedRate":0.05,"ReservoirSize":1,"ServiceName":"*","ServiceType":"*","Host":"*","HTTPMethod":"*","URLPath":"*","Version":1,"Attributes":{}},"CreatedAt":epoch,"ModifiedAt":epoch}),
        )?,
    ))
}
fn list(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    q.auth.authorize("*")?;
    if q.input.contains_key("NextToken") {
        return Err(invalid(
            "GetSamplingRules returns every rule in one page; NextToken is not supported.",
        )
        .into());
    }
    let mut rows = read::list(q.db, "xray", &q.call.region, "samplingRule", "")?;
    if !rows.iter().any(|r| r.name == "Default") {
        rows.push(default_rule(q)?)
    }
    let mut records = vec![];
    for row in rows {
        let doc = attach::plain(&row.document)?;
        let priority = doc["SamplingRule"]["Priority"]
            .as_i64()
            .ok_or_else(attach::internal)?;
        records.push((priority, row.name, doc));
    }
    records.sort_by(|a, b| (a.0, &a.1).cmp(&(b.0, &b.1)));
    attach::reply(
        q,
        &json!({"SamplingRuleRecords":records.into_iter().map(|(_,_,d)|d).collect::<Vec<_>>()}),
    )
}
fn create(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let mut input = attach::plain(q.input)?;
    let rule = &mut input["SamplingRule"];
    let name = rule["RuleName"].as_str().map(str::to_owned);
    let target = arn(q, name.as_deref().unwrap_or("*"));
    q.auth.authorize(&target)?;
    if !rule["RuleARN"].is_null() {
        return Err(invalid(
            "RuleARN is assigned by the service; create a sampling rule by RuleName.",
        )
        .into());
    }
    let name = name.ok_or_else(|| invalid("RuleName is required to create a sampling rule."))?;
    if !(1..=32).contains(&name.len())
        || !name
            .bytes()
            .all(|c| c.is_ascii_alphanumeric() || b"_.-".contains(&c))
    {
        return Err(invalid(
            "RuleName may hold letters, digits, hyphens, underscores and periods in the simulator.",
        )
        .into());
    }
    let duplicate = || invalid(format!("A sampling rule named {name} already exists."));
    if name == "Default" {
        return Err(duplicate().into());
    }
    if rule["Version"] != 1 {
        return Err(invalid("Version must be 1.").into());
    }
    let tags = attach::requested_tags(q, "Tags");
    if tags.len() > 50 {
        return Err(invalid("At most 50 tags are supported per resource.").into());
    }
    rule["RuleARN"] = json!(target);
    if rule["Attributes"].is_null() {
        rule["Attributes"] = json!({})
    }
    let now = stamp::format(q.env.now);
    let doc = json!({"SamplingRule":rule,"CreatedAt":now,"ModifiedAt":now});
    let mut item = row(q, &name, attach::document(&doc)?);
    item.tags = tags;
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    let rows = read::list(&tx, "xray", &q.call.region, "samplingRule", "")?;
    if rows.iter().any(|r| r.name == name) {
        return Err(duplicate().into());
    }
    if rows.iter().filter(|r| r.name != "Default").count() >= 25 {
        return Err(attach::fault(
            "limit",
            "RuleLimitExceededException",
            "A Region holds at most 25 custom sampling rules.",
        )
        .into());
    }
    item.seq = write::next_seq(&tx)?;
    write::insert_row(&tx, &item)?;
    crate::mutation::commit(q.call.request, tx)?;
    attach::reply(q, &json!({"SamplingRuleRecord":doc}))
}
fn change(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let delete = q.call.name == "DeleteSamplingRule";
    let input = attach::plain(q.input)?;
    let sel = if delete {
        &input
    } else {
        &input["SamplingRuleUpdate"]
    };
    let target = match (sel["RuleName"].as_str(), sel["RuleARN"].as_str()) {
        (Some(name), None) => arn(q, name),
        (None, Some(s)) => s.to_owned(),
        _ => return Err(invalid("Specify exactly one of RuleName or RuleARN.").into()),
    };
    q.auth.authorize(&target)?;
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    let mut item = match read::find_arn(&tx, "xray", &target) {
        Ok(r) if r.region == q.call.region && r.kind == "samplingRule" => r,
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows))
            if target == arn(q, "Default") =>
        {
            default_rule(q)?
        }
        Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(invalid(format!("The sampling rule {target} does not exist.")).into());
        }
        Err(e) => return Err(e.into()),
    };
    let mut doc = attach::plain(&item.document)?;
    if !doc["SamplingRule"].is_object() {
        return Err(attach::internal().into());
    }
    if delete {
        if item.name == "Default" {
            return Err(invalid("The Default sampling rule cannot be deleted.").into());
        }
        write::delete_row(&tx, &item)?;
    } else {
        let fields = sel.as_object().ok_or_else(attach::internal)?;
        if fields.len() == 1 {
            return Err(invalid("Specify at least one sampling rule member to change.").into());
        }
        for (key, v) in fields {
            if matches!(key.as_str(), "RuleName" | "RuleARN") {
                continue;
            }
            if item.name == "Default" && !matches!(key.as_str(), "FixedRate" | "ReservoirSize") {
                return Err(invalid(
                    "The Default sampling rule accepts only FixedRate and ReservoirSize.",
                )
                .into());
            }
            doc["SamplingRule"][key] = v.clone();
        }
        if sel["Priority"]
            .as_i64()
            .is_some_and(|n| !(1..=9999).contains(&n))
        {
            return Err(invalid("Priority must be between 1 and 9999.").into());
        }
        if sel["FixedRate"]
            .as_f64()
            .is_some_and(|n| !(0.0..=1.0).contains(&n))
        {
            return Err(invalid("FixedRate must be between 0 and 1.").into());
        }
        if sel["ReservoirSize"].as_i64().is_some_and(|n| n < 0) {
            return Err(invalid("ReservoirSize must not be negative.").into());
        }
        doc["ModifiedAt"] = json!(stamp::format(q.env.now));
        item.document = attach::document(&doc)?;
        if item.seq == 0 {
            item.seq = write::next_seq(&tx)?;
            write::insert_row(&tx, &item)?
        } else {
            write::update_row(&tx, &item)?
        }
    }
    crate::mutation::commit(q.call.request, tx)?;
    attach::reply(q, &json!({"SamplingRuleRecord":doc}))
}
