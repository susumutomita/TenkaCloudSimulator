//! Local group definitions. No repository membership lookup is performed.
use super::{Fields, Service, Validator, Value, text};
use crate::{
    raw::{Fault, Raw},
    value::Failure,
    wire::unique_group_json,
};

fn bad_request(message: &str) -> Failure {
    Failure {
        fault: Fault::invalid(message),
        code: Some("BadRequestException".into()),
        fields: Fields::new(),
    }
}

fn query(value: Option<&Raw>) -> Result<(), Failure> {
    let invalid = || {
        bad_request(
            "Use TAG_FILTERS_1_0 with AWS::ECR::Repository and one exact tag key and value.",
        )
    };
    let Some(Raw::Object(q)) = value else {
        return Err(invalid());
    };
    let Some(Raw::String(raw)) = q.get("Query") else {
        return Err(invalid());
    };
    if !matches!(q.get("Type"),Some(Raw::String(s)) if s=="TAG_FILTERS_1_0")
        || raw.len() > 4096
        || !unique_group_json(raw.as_bytes())
    {
        return Err(invalid());
    }
    let doc: Value = serde_json::from_str(raw).map_err(|_| invalid())?;
    let tags = &doc["TagFilters"];
    let tag = &tags[0];
    let values = &tag["Values"];
    if doc.as_object().is_none_or(|o| o.len() != 2)
        || doc["ResourceTypeFilters"] != serde_json::json!(["AWS::ECR::Repository"])
        || tags.as_array().is_none_or(|a| a.len() != 1)
        || tag.as_object().is_none_or(|o| o.len() != 2)
        || tag["Key"]
            .as_str()
            .is_none_or(|s| s.is_empty() || s.chars().count() > 128)
        || values.as_array().is_none_or(|a| a.len() != 1)
        || values[0]
            .as_str()
            .is_none_or(|s| s.is_empty() || s.chars().count() > 256)
    {
        return Err(invalid());
    }
    Ok(())
}

fn create(input: &Fields) -> Result<(), Failure> {
    if let Some(Raw::String(name)) = input.get("Name")
        && name.to_lowercase().starts_with("aws")
    {
        return Err(bad_request(
            "Resource group names cannot start with AWS; that prefix is reserved.",
        ));
    }
    if let Some(q) = input.get("ResourceQuery") {
        query(Some(q))?;
    }
    Ok(())
}

fn identifier(input: &Fields) -> Result<(), Failure> {
    if !input.contains_key("Group") {
        return Err(bad_request("Specify the group name or ARN with Group."));
    }
    Ok(())
}

fn update_query(input: &Fields) -> Result<(), Failure> {
    identifier(input)?;
    query(input.get("ResourceQuery"))
}

pub(super) fn require_query(document: &Fields) -> Result<(), Failure> {
    if matches!(document.get("ResourceQuery"), None | Some(Raw::Null)) {
        return Err(bad_request("The group has no supported resource query."));
    }
    Ok(())
}

pub(super) fn replacement(service: &Service, spec: &Value) -> bool {
    service.definition().model == "resource-groups"
        && spec["Name"] == "UpdateGroupQuery"
        && spec["Kind"] == "update"
        && spec["Resource"] == "group"
        && spec["Lookup"] == "Group"
        && spec["Check"] == "resource-groups.UpdateGroupQuery.check"
        && spec["CheckReplacement"] == "resource-groups.UpdateGroupQuery.checkReplacement"
}

pub(super) fn validator(service: &Service, spec: &Value) -> Option<Validator> {
    if spec["Resource"] != "group" {
        return None;
    }
    let name = text(spec, "Name");
    if text(spec, "Check") != format!("resource-groups.{name}.check") {
        return None;
    }
    match (text(spec, "Kind"), name, text(spec, "Lookup")) {
        ("create", "CreateGroup", "") => Some(create),
        ("read", "GetGroup" | "GetGroupQuery", "Group")
        | ("update", "UpdateGroup", "Group")
        | ("delete", "DeleteGroup", "Group") => Some(identifier),
        _ if replacement(service, spec) => Some(update_query),
        _ => None,
    }
}

#[test]
fn resource_groups_local_query() {
    let mut fields=crate::raw::json_object(br#"{"Name":"platform","ResourceQuery":{"Type":"TAG_FILTERS_1_0","Query":"{\"ResourceTypeFilters\":[\"AWS::ECR::Repository\"],\"TagFilters\":[{\"Key\":\"team\",\"Values\":[\"blue\"]}]}"}}"#).unwrap();
    assert!(create(&fields).is_ok());
    assert!(require_query(&fields).is_ok());
    let name = fields.remove("Name").unwrap();
    fields.insert("Group".into(), name);
    assert!(update_query(&fields).is_ok());
}
