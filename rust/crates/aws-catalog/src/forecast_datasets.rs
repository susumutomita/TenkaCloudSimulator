//! Forecast dataset hooks after official request shape validation.
//! Use the same transaction for these checks and the catalog write.
use super::{Fault, Result, document};
use rusqlite::Transaction;
use serde_json::Value;

fn frequency(value: &str) -> Result<()> {
    let split = value.bytes().take_while(u8::is_ascii_digit).count();
    let (digits, unit) = value.split_at(split);
    let max = match unit {
        "min" if !digits.is_empty() => 59,
        "H" => 23,
        "D" => 6,
        "W" => 4,
        "M" => 11,
        "Y" => 1,
        _ => return Err(Fault::InvalidInput),
    };
    if digits.starts_with('0') || split > 2 || digits.parse::<u8>().unwrap_or(1) > max {
        return Err(Fault::InvalidInput);
    }
    Ok(())
}

/// CreateDataset runs these checks before the common tag check.
pub fn check_dataset(input: &Value) -> Result<()> {
    let freq = input.get("DataFrequency");
    if (input["DatasetType"] == "RELATED_TIME_SERIES" && freq.is_none())
        || input.get("EncryptionConfig").is_some()
    {
        return Err(Fault::InvalidInput);
    }
    if let Some(value) = freq {
        frequency(value.as_str().ok_or(Fault::InvalidInput)?)?;
    }
    check_tags(input)
}

/// Also used for CreateDatasetGroup, TagResource and UntagResource.
pub fn check_tags(input: &Value) -> Result<()> {
    for key in input["Tags"]
        .as_array()
        .into_iter()
        .flatten()
        .map(|tag| &tag["Key"])
        .chain(input["TagKeys"].as_array().into_iter().flatten())
    {
        let key = key.as_str().ok_or(Fault::InvalidInput)?;
        if key.get(..4).is_some_and(|s| s.eq_ignore_ascii_case("aws:")) {
            return Err(Fault::InvalidInput);
        }
    }
    Ok(())
}

/// Check the create document or the replacement before writing its owner.
pub fn check_group(tx: &Transaction<'_>, region: &str, group: &Value) -> Result<()> {
    let Some(members) = group.get("DatasetArns") else {
        return Ok(());
    };
    let members = members.as_array().ok_or(Fault::InvalidInput)?;
    if members.len() > 3 {
        return Err(Fault::InvalidInput);
    }
    let mut types = Vec::<String>::new();
    for member in members {
        let arn = member.as_str().ok_or(Fault::InvalidInput)?;
        let dataset = document(tx, region, "dataset", arn)?;
        let kind = dataset["DatasetType"].as_str().ok_or(Fault::Storage)?;
        if dataset["Domain"] != group["Domain"] || types.iter().any(|t| t == kind) {
            return Err(Fault::InvalidInput);
        }
        types.push(kind.to_owned());
    }
    Ok(())
}

/// UpdateDatasetGroup. The caller persists the returned document via the
/// catalog's generation-checked, budgeted update in this transaction.
pub fn replacement(
    tx: &Transaction<'_>,
    region: &str,
    input: &Value,
    now: &str,
    mut allow: impl FnMut(&str, &str) -> bool,
) -> Result<Value> {
    let arn = input["DatasetGroupArn"]
        .as_str()
        .ok_or(Fault::InvalidInput)?;
    let members = input["DatasetArns"].as_array().ok_or(Fault::InvalidInput)?;
    for resource in std::iter::once(&input["DatasetGroupArn"]).chain(members) {
        let resource = resource.as_str().ok_or(Fault::InvalidInput)?;
        if !allow("forecast:UpdateDatasetGroup", resource) {
            return Err(Fault::Denied);
        }
    }
    let mut group = document(tx, region, "datasetGroup", arn)?;
    group["DatasetArns"] = input["DatasetArns"].clone();
    check_group(tx, region, &group)?;
    group["LastModificationTime"] = Value::from(now);
    Ok(group)
}

/// CheckDelete uses the resolved dataset ID, including for failed imports.
pub fn check_delete(tx: &Transaction<'_>, region: &str, id: &str) -> Result<()> {
    let in_use: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_catalog_resources
         WHERE service='forecast' AND region=? AND kind='datasetImportJob' AND parent=?)",
        [region, id],
        |row| row.get(0),
    )?;
    if in_use {
        return Err(Fault::ResourceInUse);
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use rusqlite::{Connection, params};
    use serde_json::json;

    #[test]
    fn group_replacement_checks_every_member_before_returning_a_write() {
        let mut db = Connection::open_in_memory().unwrap();
        db.execute_batch(include_str!("../../../generated/schema/default.sql"))
            .unwrap();
        let tx = db.transaction().unwrap();
        let group = json!({"Domain":"RETAIL","DatasetArns":[],"Status":"ACTIVE"});
        for (kind, arn, doc) in [
            ("datasetGroup", "group", group.clone()),
            (
                "dataset",
                "sales",
                json!({"Domain":"RETAIL","DatasetType":"TARGET_TIME_SERIES"}),
            ),
            (
                "dataset",
                "other",
                json!({"Domain":"CUSTOM","DatasetType":"ITEM_METADATA"}),
            ),
        ] {
            tx.execute(
                "INSERT INTO aws_catalog_resources VALUES('forecast','us-east-1',?,'',?,?,?,?,'{}',1,1)",
                params![kind, arn, arn, arn, doc.to_string()],
            ).unwrap();
        }
        let update = |members: Value, denied: &str| {
            let input = json!({"DatasetGroupArn":"group","DatasetArns":members});
            replacement(&tx, "us-east-1", &input, "now", |_, arn| arn != denied)
        };
        assert_eq!(
            update(json!(["absent", "sales"]), "sales"),
            Err(Fault::Denied)
        );
        assert_eq!(update(json!(["absent"]), ""), Err(Fault::NotFound));
        assert_eq!(
            update(json!(["sales", "sales"]), ""),
            Err(Fault::InvalidInput)
        );
        assert_eq!(update(json!(["other"]), ""), Err(Fault::InvalidInput));
        assert_eq!(
            update(json!(["sales"]), "").unwrap(),
            json!({"Domain":"RETAIL","DatasetArns":["sales"],"Status":"ACTIVE","LastModificationTime":"now"})
        );
        assert_eq!(
            document(&tx, "us-east-1", "datasetGroup", "group").unwrap(),
            group
        );
        tx.execute(
            "INSERT INTO aws_catalog_resources VALUES('forecast','us-east-1','datasetImportJob','sales','job','job','job','{}','{}',2,1)",
            [],
        ).unwrap();
        assert_eq!(
            check_delete(&tx, "us-east-1", "sales"),
            Err(Fault::ResourceInUse)
        );
        check_delete(&tx, "us-east-1", "other").unwrap();
        check_dataset(&json!({"DatasetType":"RELATED_TIME_SERIES","DataFrequency":"59min"}))
            .unwrap();
        assert_eq!(
            check_dataset(&json!({"DataFrequency":"60min"})),
            Err(Fault::InvalidInput)
        );
        assert_eq!(
            check_tags(&json!({"TagKeys":["AwS:demo"]})),
            Err(Fault::InvalidInput)
        );
    }
}
