//! SageMaker project metadata. Provisioning a product or a template is unsupported.
use super::{Check, Fault, Fields};
use crate::raw::Raw;

pub(super) const CREATE: Check = Check {
    sites: &["sagemaker.CreateProject.check"],
    code: Some("ValidationException"),
    run: |input| project(input),
};

pub(super) const UPDATE: Check = Check {
    sites: &["sagemaker.UpdateProject.check"],
    code: Some("ValidationException"),
    run: |input| {
        project(input)?;
        if input.contains_key("Tags") {
            return Err(Fault::invalid(
                "Tags: change tags with AddTags and DeleteTags.",
            ));
        }
        Ok(())
    },
};

// Preserve Go's refusal order even when multiple options are present.
fn project(input: &Fields) -> Result<(), Fault> {
    for member in [
        "ServiceCatalogProvisioningDetails",
        "ServiceCatalogProvisioningUpdateDetails",
        "TemplateProviders",
        "TemplateProvidersToUpdate",
    ] {
        if input.contains_key(member) {
            return Err(Fault::invalid(format!(
                "{member}: the simulator provisions no AWS Service Catalog product or template provider."
            )));
        }
    }
    Ok(())
}

pub(super) const LIST: Check = Check {
    sites: &["sagemaker.ListProjects.check"],
    code: Some("ValidationException"),
    run: |input| {
        if let Some(by) = input.get("SortBy")
            && !matches!(by, Raw::String(value) if value == "CreationTime")
        {
            return Err(Fault::invalid(
                "SortBy Name is not supported: projects are listed by CreationTime.",
            ));
        }
        if let Some(order) = input.get("SortOrder")
            && !matches!(order, Raw::String(value) if value == "Ascending")
        {
            return Err(Fault::invalid(
                "SortOrder Descending is not supported: projects are listed in Ascending order.",
            ));
        }
        Ok(())
    },
};

#[cfg(test)]
mod tests {
    use super::*;

    fn check(rule: &Check, json: &str, message: Option<&str>) {
        let mut fields = crate::raw::json_object(json.as_bytes()).unwrap();
        let before = fields.clone();
        let result = crate::checks::apply(rule.sites[0], &mut fields);
        assert_eq!(fields, before);
        if let Some(expected) = message {
            let failure = result.unwrap_err();
            assert_eq!(failure.code.as_deref(), Some("ValidationException"));
            assert_eq!(failure.fault.message, expected);
        } else {
            result.unwrap();
        }
    }

    #[test]
    fn metadata_only_creation_and_description_update_preserve_input() {
        check(
            &CREATE,
            r#"{"ProjectName":"Alpha","Tags":[{"Key":"team","Value":"fixture"}]}"#,
            None,
        );
        check(
            &UPDATE,
            r#"{"ProjectName":"Alpha","ProjectDescription":"second"}"#,
            None,
        );
        check(
            &UPDATE,
            r#"{"ProjectName":"Alpha","Tags":[]}"#,
            Some("Tags: change tags with AddTags and DeleteTags."),
        );
        for (rule, member, value) in [
            (
                &CREATE,
                "ServiceCatalogProvisioningDetails",
                r#"{"ProductId":"prod-example"}"#,
            ),
            (&CREATE, "TemplateProviders", "[]"),
            (&UPDATE, "ServiceCatalogProvisioningUpdateDetails", "{}"),
            (&UPDATE, "TemplateProvidersToUpdate", "[]"),
        ] {
            check(
                rule,
                &format!(r#"{{"ProjectName":"Alpha","Tags":[],"{member}":{value}}}"#),
                Some(&format!(
                    "{member}: the simulator provisions no AWS Service Catalog product or template provider."
                )),
            );
        }
    }

    #[test]
    fn only_creation_time_ascending_is_supported() {
        check(&LIST, "{}", None);
        check(
            &LIST,
            r#"{"SortBy":"CreationTime","SortOrder":"Ascending"}"#,
            None,
        );
        check(
            &LIST,
            r#"{"SortBy":"Name","SortOrder":"Descending"}"#,
            Some("SortBy Name is not supported: projects are listed by CreationTime."),
        );
        check(
            &LIST,
            r#"{"SortOrder":"Descending"}"#,
            Some("SortOrder Descending is not supported: projects are listed in Ascending order."),
        );
    }
}
