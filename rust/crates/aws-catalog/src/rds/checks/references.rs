use super::*;
fn reference(input: &Fields, key: &str) -> Result<Option<Raw>, Failure> {
    let Some(s) = text(input, key) else {
        return Ok(None);
    };
    if !groups::name(s, 255, ".:") {
        return Err(invalid(format!("{key} is not a valid group name.")));
    }
    Ok(Some(Raw::String(s.to_ascii_lowercase())))
}
fn security(input: &mut Fields) -> Check {
    let Some(Raw::Array(ids)) = input.get("VpcSecurityGroupIds") else {
        return Ok(());
    };
    let mut values = Vec::with_capacity(ids.len());
    for id in ids {
        if !groups::network_id(id, "sg-") {
            return Err(invalid(
                "Security group IDs look like sg-0123456789abcdef0.",
            ));
        }
        values.push(Raw::Object(Fields::from([
            ("VpcSecurityGroupId".into(), id.clone()),
            ("Status".into(), Raw::String("active".into())),
        ])));
    }
    input.remove("VpcSecurityGroupIds");
    input.insert("VpcSecurityGroups".into(), Raw::Array(values));
    Ok(())
}
fn membership(input: &mut Fields, key: &str, field: &str, stored: &str, status: &str) -> Check {
    if let Some(value) = reference(input, key)? {
        input.remove(key);
        let entry = Fields::from([
            (stored.into(), value),
            (status.into(), Raw::String("in-sync".into())),
        ]);
        input.insert(field.into(), Raw::Array(vec![Raw::Object(entry)]));
    }
    Ok(())
}
pub fn instance_references(input: &mut Fields) -> Check {
    membership(
        input,
        "DBParameterGroupName",
        "DBParameterGroups",
        "DBParameterGroupName",
        "ParameterApplyStatus",
    )?;
    membership(
        input,
        "OptionGroupName",
        "OptionGroupMemberships",
        "OptionGroupName",
        "Status",
    )?;
    if let Some(name) = reference(input, "DBSubnetGroupName")? {
        input.remove("DBSubnetGroupName");
        input.insert(
            "DBSubnetGroup".into(),
            Raw::Object(Fields::from([("DBSubnetGroupName".into(), name)])),
        );
    }
    security(input)
}
pub fn cluster_references(input: &mut Fields) -> Check {
    for key in ["DBClusterParameterGroupName", "DBSubnetGroupName"] {
        if let Some(name) = reference(input, key)? {
            input.insert(key.into(), name);
        }
    }
    membership(
        input,
        "OptionGroupName",
        "DBClusterOptionGroupMemberships",
        "DBClusterOptionGroupName",
        "Status",
    )?;
    security(input)
}
pub fn omit(doc: &mut Fields) {
    if matches!(
        text(doc, "Engine"),
        None | Some("" | "aurora-mysql" | "aurora-postgresql" | "neptune" | "docdb")
    ) {
        return;
    }
    for (key, status) in [
        ("DBParameterGroups", "ParameterApplyStatus"),
        ("OptionGroupMemberships", "Status"),
    ] {
        if let Some(Raw::Array(groups)) = doc.get_mut(key) {
            for group in groups {
                if let Raw::Object(fields) = group {
                    fields.remove(status);
                }
            }
        }
    }
}
pub fn merged(doc: &mut Fields) -> Check {
    omit(doc);
    Ok(())
}
