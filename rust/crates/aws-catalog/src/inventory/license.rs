//! Caller-declared references only. No instance lookup, launch or license grants.
use super::*;
use regex::Regex;
use rusqlite::{Connection, Transaction, params};
use std::sync::LazyLock;

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "license-manager.Resources.licenseConfiguration",
        Hook::View(decorate),
    ),
    (
        "license-manager.CreateLicenseConfiguration.authorizeResource",
        Hook::Target(|_, _| "*".into()),
    ),
    (
        "license-manager.GetLicenseConfiguration.check",
        Hook::Check(arns),
    ),
    (
        "license-manager.ListLicenseConfigurations.check",
        Hook::Check(arns),
    ),
    (
        "license-manager.UpdateLicenseConfiguration.check",
        Hook::Check(arns),
    ),
    (
        "license-manager.DeleteLicenseConfiguration.check",
        Hook::Check(arns),
    ),
    (
        "license-manager.ListAssociationsForLicenseConfiguration.check",
        Hook::Check(arns),
    ),
    (
        "license-manager.ListUsageForLicenseConfiguration.check",
        Hook::Check(arns),
    ),
    (
        "license-manager.UpdateLicenseConfiguration.checkUpdate",
        Hook::Update(updated),
    ),
    (
        "license-manager.DeleteLicenseConfiguration.checkInUse",
        Hook::Stored(in_use),
    ),
    (
        "license-manager.ListLicenseSpecificationsForResource.check",
        Hook::Check(resource),
    ),
    (
        "license-manager.ListLicenseSpecificationsForResource.handle",
        Hook::Handle(list),
    ),
    (
        "license-manager.ListAssociationsForLicenseConfiguration.handle",
        Hook::Handle(list),
    ),
    (
        "license-manager.ListUsageForLicenseConfiguration.handle",
        Hook::Handle(list),
    ),
    (
        "license-manager.UpdateLicenseSpecificationsForResource.handle",
        Hook::Handle(change),
    ),
];

static CONFIG: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        "^arn:aws:license-manager:[a-z0-9-]+:[0-9]{12}:license-configuration:lic-[0-9a-f]{32}$",
    )
    .unwrap()
});
fn invalid(msg: impl Into<String>) -> Failure {
    crate::raw::Fault::invalid(msg).into()
}
fn arns(input: &mut Fields) -> attach::Checked {
    if let Some(Raw::String(s)) = input.get("LicenseConfigurationArn")
        && !CONFIG.is_match(s)
    {
        return Err(invalid(
            "LicenseConfigurationArn must be a license configuration ARN.",
        ));
    }
    if let Some(Raw::Array(items)) = input.get("LicenseConfigurationArns")
        && items
            .iter()
            .any(|i| !matches!(i,Raw::String(s) if CONFIG.is_match(s)))
    {
        return Err(invalid(
            "LicenseConfigurationArns must hold license configuration ARNs.",
        ));
    }
    Ok(())
}
fn resource(input: &mut Fields) -> attach::Checked {
    static ANY: LazyLock<Regex> =
        LazyLock::new(|| Regex::new("^arn:aws:[a-z0-9-]+:[a-z0-9-]*:(?:[0-9]{12})?:.+$").unwrap());
    if !ANY.is_match(text(input, "ResourceArn")) {
        return Err(invalid("ResourceArn must be an ARN."));
    }
    Ok(())
}
fn counts(db: &Connection, arn: &str) -> rusqlite::Result<(i64, i64)> {
    db.query_row("SELECT count(*) FILTER (WHERE resource_type='EC2_INSTANCE'), count(*) FILTER (WHERE resource_type='EC2_AMI') FROM aws_license_manager_associations WHERE configuration=?",[arn],|r|Ok((r.get(0)?,r.get(1)?)))
}
fn decorate(v: &attach::Viewed, doc: &mut Fields) -> attach::Checked {
    let (instances, images) = counts(v.db, &v.row.arn).map_err(|_| attach::internal())?;
    let mut managed = vec![];
    let mut usage = vec![];
    for (kind, n) in [("EC2_AMI", images), ("EC2_INSTANCE", instances)] {
        if n > 0 {
            managed.push(json!({"ResourceType":kind,"AssociationCount":n}))
        }
    }
    if instances > 0 {
        usage.push(json!({"ResourceType":"EC2_INSTANCE","ConsumedLicenses":instances}))
    }
    doc.extend(attach::document(&json!({"ConsumedLicenses":instances,"ConsumedLicenseSummaryList":usage,"ManagedResourceSummaryList":managed}))?);
    Ok(())
}
fn in_use(_: &mut Lookup, tx: &Transaction, row: &mut store::Row) -> Result<()> {
    if counts(tx, &row.arn)? != (0, 0) {
        return Err(attach::fault("validation","InvalidParameterValueException","The license configuration is associated with resources; disassociate them before deleting it.").into());
    }
    Ok(())
}
fn rules(row: &store::Row) -> bool {
    matches!(row.document.get("LicenseRules"),Some(Raw::Array(v)) if !v.is_empty())
}
fn updated(_: &mut Lookup, tx: &Transaction, old: &store::Row, row: &store::Row) -> Result<()> {
    if counts(tx, &row.arn)?.0 > 0 {
        if text(&row.document, "Status") == "DISABLED"
            && text(&old.document, "Status") != "DISABLED"
        {
            return Err(invalid(
                "Disassociate every instance before deactivating the license configuration.",
            )
            .into());
        }
        if rules(row) {
            return Err(invalid("The simulator does not evaluate license rules, so it does not add them to a configuration with associated instances.").into());
        }
    }
    Ok(())
}
fn config(db: &Connection, region: &str, arn: &str) -> Result<store::Row> {
    match store::read::find_arn(db, "license-manager", arn) {
        Ok(r) if r.region == region && r.kind == "licenseConfiguration" => Ok(r),
        Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => Err(invalid(
            format!("The license configuration {arn} does not exist in this Region."),
        )
        .into()),
        Err(e) => Err(e.into()),
    }
}
fn classify<'a>(q: &Lookup, arn: &'a str) -> Result<(&'static str, &'a str)> {
    static INSTANCE: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new("^arn:aws:ec2:([a-z0-9-]+):([0-9]{12}):instance/i-(?:[0-9a-f]{8}|[0-9a-f]{17})$")
            .unwrap()
    });
    static IMAGE: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new("^arn:aws:ec2:([a-z0-9-]+)::image/ami-(?:[0-9a-f]{8}|[0-9a-f]{17})$").unwrap()
    });
    if let Some(m) = INSTANCE.captures(arn) {
        if m[1] != q.call.region || &m[2] != q.env.account {
            return Err(invalid("The instance must be in this account and Region.").into());
        }
        return Ok(("EC2_INSTANCE", m.get(2).unwrap().as_str()));
    }
    if let Some(m) = IMAGE.captures(arn) {
        if m[1] != q.call.region {
            return Err(invalid("License Manager does not track an AMI across Regions.").into());
        }
        return Ok(("EC2_AMI", ""));
    }
    Err(invalid(
        "The simulator associates license configurations with EC2 instance and AMI ARNs only.",
    )
    .into())
}
fn items(v: &Value) -> &[Value] {
    v.as_array().map(Vec::as_slice).unwrap_or_default()
}
fn change(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let doc = attach::plain(q.input)?;
    let resource = text(q.input, "ResourceArn");
    let (kind, owner) = classify(q, resource)?;
    let mut specs = vec![];
    let mut seen = std::collections::BTreeSet::new();
    for (remove, key) in [
        (true, "RemoveLicenseSpecifications"),
        (false, "AddLicenseSpecifications"),
    ] {
        for item in items(&doc[key]) {
            let arn = item["LicenseConfigurationArn"].as_str().unwrap_or_default();
            let scope = item["AmiAssociationScope"].as_str().unwrap_or_default();
            if !CONFIG.is_match(arn) {
                return Err(invalid(
                    "LicenseConfigurationArn must be a license configuration ARN.",
                )
                .into());
            }
            if !seen.insert(arn) {
                return Err(
                    invalid("Each license configuration may appear once in a request.").into(),
                );
            }
            if !scope.is_empty() {
                if remove {
                    return Err(invalid("AmiAssociationScope is not accepted when removing a license configuration.").into());
                }
                if kind != "EC2_AMI" || scope != "cross-account" {
                    return Err(invalid(
                        "AmiAssociationScope accepts cross-account for an AMI only.",
                    )
                    .into());
                }
            }
            specs.push((remove, arn, scope));
        }
    }
    if specs.is_empty() {
        return Err(invalid("Name at least one license configuration to add or remove.").into());
    }
    for (_, arn, _) in &specs {
        q.auth.authorize(arn)?;
    }
    let region = &q.call.region;
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    for (remove, arn, scope) in specs {
        if remove {
            if tx.execute("DELETE FROM aws_license_manager_associations WHERE region=? AND configuration=? AND resource=?",params![region,arn,resource])?==0{return Err(invalid(format!("The license configuration {arn} is not associated with this resource.")).into())}
            continue;
        }
        let row = config(&tx, region, arn)?;
        let d = attach::plain(&row.document)?;
        if d["Status"] == "DISABLED" {
            return Err(invalid(format!(
                "The license configuration {arn} is deactivated and accepts no new resources."
            ))
            .into());
        }
        if kind == "EC2_INSTANCE" {
            if d["LicenseCountingType"] != "Instance" {
                return Err(invalid("The simulator counts instances only for the Instance counting type; it does not know the vCPUs, cores or sockets of an instance.").into());
            }
            if rules(&row) {
                return Err(invalid("The simulator does not evaluate license rules, so it does not associate an instance with a configuration that has them.").into());
            }
        }
        let now = q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64;
        if tx.execute("INSERT INTO aws_license_manager_associations(region,configuration,resource,resource_type,owner,scope,created_ms) VALUES(?,?,?,?,?,?,?) ON CONFLICT(region,configuration,resource) DO NOTHING",params![region,arn,resource,kind,owner,scope,now])?==0{return Err(invalid(format!("The license configuration {arn} is already associated with this resource.")).into())}
        if kind == "EC2_INSTANCE"
            && d["LicenseCountHardLimit"] == true
            && let Some(limit) = d["LicenseCount"].as_i64()
            && counts(&tx, arn)?.0 > limit
        {
            return Err(attach::fault(
                "validation",
                "LicenseUsageException",
                format!("The license configuration enforces a hard limit of {limit} licenses."),
            )
            .into());
        }
    }
    let (per,total):(i64,i64)=tx.query_row("SELECT count(*) FILTER (WHERE resource=?),count(*) FROM aws_license_manager_associations WHERE region=?",params![resource,region],|r|Ok((r.get(0)?,r.get(1)?)))?;
    if per > 10 {
        return Err(invalid(
            "A resource can be associated with at most 10 license configurations.",
        )
        .into());
    }
    if total > 10000 {
        return Err(invalid(
            "The simulator stores at most 10000 license configuration associations per Region.",
        )
        .into());
    }
    crate::mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}
fn list(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    let specs = q.call.name == "ListLicenseSpecificationsForResource";
    let usage = q.call.name == "ListUsageForLicenseConfiguration";
    let doc = attach::plain(q.input)?;
    let mut filters = std::collections::BTreeMap::new();
    for item in items(&doc["Filters"]) {
        let name = item["Name"].as_str().unwrap_or_default();
        if !matches!(name, "resourceAccount" | "resourceArn" | "resourceType") {
            return Err(invalid(
                "Supported filters are resourceArn, resourceType and resourceAccount.",
            )
            .into());
        }
        let [value] = items(&item["Values"]) else {
            return Err(attach::fault(
                "validation",
                "FilterLimitExceededException",
                "Each filter takes exactly one value.",
            )
            .into());
        };
        if filters
            .insert(name, value.as_str().unwrap_or_default())
            .is_some()
        {
            return Err(attach::fault(
                "validation",
                "FilterLimitExceededException",
                "Each filter may appear once.",
            )
            .into());
        }
    }
    let target = text(
        q.input,
        if specs {
            "ResourceArn"
        } else {
            "LicenseConfigurationArn"
        },
    );
    q.auth.authorize(if specs { "*" } else { target })?;
    let region = &q.call.region;
    if !specs {
        config(q.db, region, target)?;
    }
    let size = match input.get("MaxResults") {
        Some(Canonical::Integer(n)) if *n < 1 => {
            return Err(invalid("MaxResults must be at least 1.").into());
        }
        Some(Canonical::Integer(n)) => (*n as usize).min(100),
        _ => 100,
    };
    let scope = store::fingerprint(input, &["NextToken", "MaxResults"]).map_err(Failure::from)?;
    let mut last = match q.input.get("NextToken") {
        Some(Raw::String(token)) => page::page_after(token, q.call.name, region, &scope)
            .ok_or_else(|| invalid("Invalid pagination token for this request."))?,
        _ => 0,
    };
    let member = if specs {
        "LicenseSpecifications"
    } else if usage {
        "LicenseConfigurationUsageList"
    } else {
        "LicenseConfigurationAssociations"
    };
    let mut out = json!({});
    let mut result = vec![];
    let mut stmt=q.db.prepare("SELECT id,configuration,resource,resource_type,owner,scope,created_ms FROM aws_license_manager_associations WHERE region=? AND id>? AND CASE WHEN ? THEN resource ELSE configuration END=? AND (NOT ? OR resource_type='EC2_INSTANCE') ORDER BY id")?;
    let mut rows = stmt.query(params![region, last, specs, target, usage])?;
    while let Some(r) = rows.next()? {
        let resource: String = r.get(2)?;
        let kind: String = r.get(3)?;
        let owner: String = r.get(4)?;
        let association: String = r.get(5)?;
        if [
            ("resourceArn", &resource),
            ("resourceType", &kind),
            ("resourceAccount", &owner),
        ]
        .into_iter()
        .any(|(key, v)| filters.get(key).is_some_and(|s| *s != v))
        {
            continue;
        }
        if result.len() == size {
            out["NextToken"] = json!(page::page_token(q.call.name, region, &scope, last));
            break;
        }
        last = r.get(0)?;
        let mut item = if specs {
            json!({"LicenseConfigurationArn":r.get::<_,String>(1)?})
        } else {
            let mut item = json!({"ResourceArn":resource,"ResourceType":kind,"AssociationTime":timestamp(r.get(6)?)?});
            if !owner.is_empty() {
                item["ResourceOwnerId"] = json!(owner)
            }
            if usage {
                item["ConsumedLicenses"] = json!(1)
            }
            item
        };
        if !association.is_empty() && !usage {
            item["AmiAssociationScope"] = json!(association)
        }
        result.push(item)
    }
    out[member] = Value::Array(result);
    attach::reply(q, &out)
}
