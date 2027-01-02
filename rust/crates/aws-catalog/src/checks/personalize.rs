//! Personalize configuration only. Import and training have separate handlers.
use super::{Check, Fault, Fields};
use crate::raw::{self, Raw};
use tenka_sim_rules::policy::lower;
pub(super) const SOLUTION: Check = Check {
    sites: &["personalize.CreateSolution.check"],
    code: Some("InvalidInputException"),
    run: |fields| crate::personalize::check_solution(fields),
};
pub(super) const VERSION: Check = Check {
    sites: &["personalize.CreateSolutionVersion.check"],
    code: Some("InvalidInputException"),
    run: |fields| {
        if let Some(Raw::String(mode)) = fields.get("trainingMode") {
            match mode.as_str() {
                "UPDATE" => {
                    return Err(Fault::invalid(
                        "trainingMode UPDATE applies only to the User-Personalization recipe.",
                    ));
                }
                "AUTOTRAIN" => {
                    return Err(Fault::invalid(
                        "trainingMode AUTOTRAIN is used only by automatic training, which the simulator does not run.",
                    ));
                }
                _ => (),
            }
        }
        Ok(())
    },
};

pub(super) const SCHEMA: Check = Check {
    sites: &["personalize.CreateSchema.check"],
    code: Some("InvalidInputException"),
    run: |fields| schema(fields),
};
pub(super) const GROUP: Check = Check {
    sites: &["personalize.CreateDatasetGroup.check"],
    code: Some("InvalidInputException"),
    run: |fields| {
        if fields.contains_key("roleArn") != fields.contains_key("kmsKeyArn") {
            return Err(Fault::invalid(
                "roleArn is valid only together with kmsKeyArn, and kmsKeyArn needs the role that may use the key.",
            ));
        }
        Ok(())
    },
};
pub(super) const DATASET: Check = Check {
    sites: &["personalize.CreateDataset.check"],
    code: Some("InvalidInputException"),
    run: |fields| {
        if let Some(Raw::String(kind)) = fields.get("datasetType")
            && matches!(
                lower(kind).as_str(),
                "interactions" | "items" | "users" | "actions" | "action_interactions"
            )
        {
            return Ok(());
        }
        Err(Fault::invalid(
            "datasetType must be Interactions, Items, Users, Actions or Action_Interactions.",
        ))
    },
};

const RECORD: &str =
    "The schema must be Avro JSON: an object of type record with a name and a list of fields.";
const FIELD: &str = "Every schema field needs a name and a type.";

// Go decodes the embedded JSON into a struct with case-insensitive field names.
pub fn member<'a>(fields: &'a Fields, name: &str) -> Option<&'a Raw> {
    fields.get(name).or_else(|| {
        fields
            .iter()
            .find(|(key, _)| key.eq_ignore_ascii_case(name))
            .map(|(_, value)| value)
    })
}

fn schema(input: &Fields) -> Result<(), Fault> {
    let Some(Raw::String(text)) = input.get("schema") else {
        return Err(Fault::invalid(RECORD));
    };
    // The embedded schema uses Unmarshal, so trailing delimiters are invalid
    // even when the outer request decoder would stop before them.
    let document = serde_json::from_str::<&serde_json::value::RawValue>(text)
        .map_err(|_| Fault::invalid(RECORD))?;
    let record = raw::json_object(document.get().as_bytes()).map_err(|_| Fault::invalid(RECORD))?;
    let Some(Raw::Array(fields)) = member(&record, "fields") else {
        return Err(Fault::invalid(RECORD));
    };
    if fields.is_empty()
        || !matches!(member(&record, "type"), Some(Raw::String(t)) if t == "record")
        || !matches!(member(&record, "name"), Some(Raw::String(n)) if !n.is_empty())
    {
        return Err(Fault::invalid(RECORD));
    }
    // A decoding failure anywhere in the record precedes missing-field errors.
    let mut incomplete = false;
    for field in fields {
        match field {
            Raw::Null => incomplete = true,
            Raw::Object(item) => {
                match member(item, "name") {
                    None | Some(Raw::Null) => incomplete = true,
                    Some(Raw::String(name)) => incomplete |= name.is_empty(),
                    _ => return Err(Fault::invalid(RECORD)),
                }
                incomplete |= matches!(member(item, "type"), None | Some(Raw::Null));
            }
            _ => return Err(Fault::invalid(RECORD)),
        }
    }
    if incomplete {
        return Err(Fault::invalid(FIELD));
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn check(rule: &Check, mut fields: Fields, error: Option<&str>) {
        let initial = fields.clone();
        let result = crate::checks::apply(rule.sites[0], &mut fields);
        if let Some(expected) = error {
            let failure = result.unwrap_err();
            assert_eq!(failure.code.as_deref(), Some("InvalidInputException"));
            assert_eq!(failure.fault.message, expected);
        } else {
            result.unwrap();
        }
        assert_eq!(fields, initial);
    }

    #[test]
    fn schema_checks_the_record_before_each_field_without_rewriting_it() {
        let valid = r#"{"type":"record","name":"Items","fields":[{"name":"ITEM_ID","type":["null","string"]}]}"#;
        for (text, error) in [
            (valid, None),
            (&format!("{valid}}}"), Some(RECORD)),
            (
                r#"{"type":"record","name":"Items","fields":[]}"#,
                Some(RECORD),
            ),
            (
                r#"{"type":"record","name":"Items","fields":[{"type":1},{"name":2}]}"#,
                Some(RECORD),
            ),
            (
                r#"{"type":"record","name":"Items","fields":[{"name":"ITEM_ID","type":null}]}"#,
                Some(FIELD),
            ),
            (
                r#"{"type":"record","name":"Items","fields":[{}]}"#,
                Some(FIELD),
            ),
            (
                r#"{"Type":"record","NAME":"Items","Fields":[{"Name":"ITEM_ID","Type":"string"}]}"#,
                None,
            ),
        ] {
            check(
                &SCHEMA,
                Fields::from([("schema".into(), Raw::String(text.into()))]),
                error,
            );
        }
    }

    #[test]
    fn group_options_are_paired_and_dataset_types_keep_their_spelling() {
        check(&GROUP, Fields::new(), None);
        let mut pair = Fields::new();
        for member in ["roleArn", "kmsKeyArn"] {
            let single = Fields::from([(member.into(), Raw::String("demo".into()))]);
            check(
                &GROUP,
                single.clone(),
                Some(
                    "roleArn is valid only together with kmsKeyArn, and kmsKeyArn needs the role that may use the key.",
                ),
            );
            pair.extend(single);
        }
        check(&GROUP, pair, None);
        for kind in [
            "Interactions",
            "ITEMS",
            "Users",
            "actions",
            "Action_Interactions",
            "Events",
        ] {
            let fields = Fields::from([("datasetType".into(), Raw::String(kind.into()))]);
            let error = (kind == "Events").then_some(
                "datasetType must be Interactions, Items, Users, Actions or Action_Interactions.",
            );
            check(&DATASET, fields, error);
        }
    }

    #[test]
    fn manual_solution_and_version_checks_preserve_input_and_go_errors() {
        let input=raw::json_object(br#"{"recipeArn":"arn:aws:personalize:::recipe/aws-popularity-count","performAutoTraining":false}"#).unwrap();
        check(&SOLUTION, input.clone(), None);
        for (key, value, message) in [
            (
                "performAutoML",
                Raw::Bool(true),
                "performAutoML is not supported by the simulator; set recipeArn to arn:aws:personalize:::recipe/aws-popularity-count.",
            ),
            (
                "recipeArn",
                Raw::String("arn:aws:personalize:::recipe/unsupported".into()),
                "The simulator trains only the Popularity-Count recipe (arn:aws:personalize:::recipe/aws-popularity-count); recipe \"arn:aws:personalize:::recipe/unsupported\" is not supported.",
            ),
            (
                "performAutoTraining",
                Raw::Bool(true),
                "Automatic training is not supported by the simulator; set performAutoTraining to false and call CreateSolutionVersion.",
            ),
            (
                "performHPO",
                Raw::Bool(true),
                "performHPO is not supported: Popularity-Count has no exposed hyperparameters.",
            ),
        ] {
            let mut fields = input.clone();
            fields.insert(key.into(), value);
            check(&SOLUTION, fields, Some(message));
        }
        for (mode, message) in [
            (
                "UPDATE",
                "trainingMode UPDATE applies only to the User-Personalization recipe.",
            ),
            (
                "AUTOTRAIN",
                "trainingMode AUTOTRAIN is used only by automatic training, which the simulator does not run.",
            ),
        ] {
            check(
                &VERSION,
                Fields::from([("trainingMode".into(), Raw::String(mode.into()))]),
                Some(message),
            );
        }
    }
}
