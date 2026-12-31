use super::*;
use regex::Regex;
use std::sync::LazyLock;

pub const SITES: &[&str] = &[
    "memorydb.CreateParameterGroup.check",
    "memorydb.CreateSubnetGroup.check",
    "memorydb.UpdateSubnetGroup.check",
    "memorydb.CreateUser.check",
    "memorydb.UpdateUser.check",
    "memorydb.TagResource.check",
    "memorydb.UntagResource.check",
];
pub(super) fn builtin(arn: &str) -> bool {
    static BUILTIN: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r"^arn:[a-z-]+:memorydb:[a-z0-9-]*:[0-9]{12}:(acl/open-access|user/default)$")
            .unwrap()
    });
    BUILTIN.is_match(arn)
}
pub(super) fn tag_rule(doc: &Fields) -> Result<()> {
    if let Some(Raw::Array(items)) = doc.get("Tags") {
        for tag in items {
            let Raw::Object(fields) = tag else { continue };
            let key = text(fields, "Key");
            if key.starts_with("aws:") {
                return Err(invalid("Tag keys must not use the reserved aws: prefix."));
            }
            if key
                .chars()
                .chain(text(fields, "Value").chars())
                .any(char::is_control)
            {
                return Err(invalid(
                    "Tag keys and values must not contain control characters.",
                ));
            }
        }
    }
    Ok(())
}
fn auth(fields: &mut Fields) -> Result<()> {
    if let Some(Raw::Object(mode)) = fields.get("AuthenticationMode") {
        if text(mode, "Type") != "iam" || !matches!(mode.get("Passwords"), None | Some(Raw::Null)) {
            return Err(invalid(
                "Only iam authentication is supported: the simulator never stores passwords.",
            ));
        }
        fields.remove("AuthenticationMode");
        fields.insert(
            "Authentication".into(),
            Raw::Object(Fields::from([("Type".into(), Raw::String("iam".into()))])),
        );
    }
    Ok(())
}
fn check(id: &str, fields: &mut Fields) -> Result<()> {
    match id {
        "memorydb.CreateParameterGroup.check" => tag_rule(fields),
        "memorydb.CreateSubnetGroup.check" | "memorydb.UpdateSubnetGroup.check" => {
            tag_rule(fields)?;
            if let Some(Raw::Array(ids)) = fields.remove("SubnetIds") {
                if ids.len() > 20 {
                    return Err(fault(
                        "validation",
                        "SubnetQuotaExceededFault",
                        "A subnet group holds at most 20 subnets.",
                    ));
                }
                let subnets = ids
                    .into_iter()
                    .map(|id| Raw::Object(Fields::from([("Identifier".into(), id)])))
                    .collect();
                fields.insert("Subnets".into(), Raw::Array(subnets));
            }
            Ok(())
        }
        "memorydb.CreateUser.check" => {
            let name = text(fields, "UserName");
            if name == "default" {
                return Err(invalid(
                    "The default user is built in and cannot be created.",
                ));
            }
            valid_name("UserName", name)?;
            tag_rule(fields)?;
            auth(fields)
        }
        "memorydb.UpdateUser.check" => {
            if text(fields, "UserName") == "default" {
                return Err(invalid("The default user cannot be modified."));
            }
            auth(fields)
        }
        "memorydb.TagResource.check" | "memorydb.UntagResource.check" => {
            if builtin(text(fields, "ResourceArn")) {
                return Err(invalid(
                    "The built-in open-access ACL and default user are not stored and carry no tags in the simulator.",
                ));
            }
            tag_rule(fields)
        }
        _ => Err(crate::authorize::internal().into()),
    }
}
pub fn apply(id: &str, fields: &mut Fields) -> std::result::Result<(), Failure> {
    check(id, fields).map_err(|e| match e {
        Error::Modeled(f) => f,
        Error::Store(_) => crate::authorize::internal(),
    })
}
pub fn group_in_use(db: &Connection, group: &Row) -> Result<()> {
    let (member, code) = match group.kind.as_str() {
        "parameterGroup" => ("ParameterGroupName", "InvalidParameterGroupStateFault"),
        "subnetGroup" => ("SubnetGroupName", "SubnetGroupInUseFault"),
        _ => return Err(crate::authorize::internal().into()),
    };
    for c in read::list(db, "memorydb", &group.region, "cluster", "")? {
        if text(&c.document, member) == group.name {
            return Err(fault(
                "dependents",
                code,
                format!(
                    "{} is used by cluster {}.",
                    member.trim_end_matches("Name"),
                    c.name
                ),
            ));
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn only_iam_is_stored_and_no_password_is_accepted() {
        for raw in [r#"{"Type":"iam","Passwords":[]}"#, r#"{"Type":"password"}"#] {
            let mut fields = Fields::from([(
                "AuthenticationMode".into(),
                Raw::Object(crate::raw::json_object(raw.as_bytes()).unwrap()),
            )]);
            assert!(apply("memorydb.UpdateUser.check", &mut fields).is_err());
            assert!(!fields.contains_key("Authentication"));
        }
        let mut fields =
            crate::raw::json_object(br#"{"UserName":"test","AuthenticationMode":{"Type":"iam"}}"#)
                .unwrap();
        apply("memorydb.CreateUser.check", &mut fields).unwrap();
        assert_eq!(
            fields,
            crate::raw::json_object(br#"{"UserName":"test","Authentication":{"Type":"iam"}}"#)
                .unwrap()
        );
    }
    #[test]
    fn names_and_reserved_tags() {
        for name in ["", "-abc", "12a", "trail-", "bad--name", "ä"] {
            assert!(valid_name("UserName", name).is_err());
        }
        assert!(valid_name("UserName", "a-123").is_ok());
        assert!(builtin(
            "arn:aws:memorydb:us-east-1:000000000000:user/default"
        ));
        assert!(builtin(
            "arn:aws:memorydb:us-east-1:000000000000:acl/open-access"
        ));
        for raw in [
            r#"{"Tags":[{"Key":"aws:k"}]}"#,
            r#"{"Tags":[{"Key":"test","Value":"a\nb"}]}"#,
        ] {
            assert!(tag_rule(&crate::raw::json_object(raw.as_bytes()).unwrap()).is_err())
        }
    }
}
