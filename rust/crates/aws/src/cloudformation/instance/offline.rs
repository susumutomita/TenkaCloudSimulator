//! Offline stack-user-data uses the regular template compiler with region
//! ap-northeast-1 and CAPABILITY_NAMED_IAM, stopping before authorization,
//! registration or launch. These helpers replace only the SSM resolver
//! and extract the first enabled instance from the compiled record.
use super::{BTreeMap, Error, KIND, Record, Result, user_data};

pub(in crate::cloudformation) fn resolve(
    keys: &BTreeMap<String, String>,
) -> Result<BTreeMap<String, String>> {
    keys.iter()
        .map(|(name, key)| {
            if !key.starts_with("/aws/service/ami-") {
                return Err(Error::validation(format!(
                    "parameter {name} reads {key}, which is only known in a running simulator"
                )));
            }
            Ok((name.clone(), "ami-00000000000000000".to_owned()))
        })
        .collect()
}

pub(in crate::cloudformation) fn script(record: &Record) -> Result<Vec<u8>> {
    record
        .resources
        .iter()
        .filter(|resource| resource.kind == KIND)
        .find_map(|resource| resource.properties["UserData"].as_str())
        .ok_or_else(|| Error::validation("the template has no AWS::EC2::Instance with UserData"))
        .and_then(user_data)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::cfn::records::Resource;
    use serde_json::json;

    #[test]
    fn only_public_image_parameters_have_an_offline_value() {
        let mut keys = BTreeMap::from([(
            "Image".into(),
            "/aws/service/ami-amazon-linux-latest/local".into(),
        )]);
        assert_eq!(resolve(&keys).unwrap()["Image"], "ami-00000000000000000");
        keys.insert("Other".into(), "/local/other".into());
        assert_eq!(
            resolve(&keys).unwrap_err().1,
            "parameter Other reads /local/other, which is only known in a running simulator"
        );
    }

    #[test]
    fn extracts_the_first_enabled_instance_only() {
        let mut record = Record::default();
        let mut r = Resource {
            kind: "AWS::SSM::Parameter".into(),
            properties: json!({"UserData":"YQ=="}),
            ..Default::default()
        };
        record.resources.push(r.clone());
        assert!(script(&record).is_err());
        r.kind = KIND.into();
        r.properties["UserData"] = json!("Yg==");
        record.resources.push(r.clone());
        r.properties["UserData"] = json!("Yw==");
        record.resources.push(r);
        assert_eq!(script(&record).unwrap(), b"b");
    }
}
