//! Local configuration metadata and read-only usage summaries.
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
        "license-manager.ListUsageForLicenseConfiguration.handle",
        Hook::Handle(list),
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
fn items(v: &Value) -> &[Value] {
    v.as_array().map(Vec::as_slice).unwrap_or_default()
}
fn list(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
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
    let target = text(q.input, "LicenseConfigurationArn");
    q.auth.authorize(target)?;
    let region = &q.call.region;
    config(q.db, region, target)?;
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
    let mut out = json!({});
    let mut result = vec![];
    let mut stmt = q.db.prepare(
        "SELECT id,resource,resource_type,owner,created_ms FROM aws_license_manager_associations
         WHERE region=? AND id>? AND configuration=? AND resource_type='EC2_INSTANCE' ORDER BY id",
    )?;
    let mut rows = stmt.query(params![region, last, target])?;
    while let Some(r) = rows.next()? {
        let resource: String = r.get(1)?;
        let kind: String = r.get(2)?;
        let owner: String = r.get(3)?;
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
        let mut item = json!({"ResourceArn":resource,"ResourceType":kind,
            "AssociationTime":timestamp(r.get(4)?)?,"ConsumedLicenses":1});
        if !owner.is_empty() {
            item["ResourceOwnerId"] = json!(owner)
        }
        result.push(item)
    }
    out["LicenseConfigurationUsageList"] = Value::Array(result);
    attach::reply(q, &out)
}
