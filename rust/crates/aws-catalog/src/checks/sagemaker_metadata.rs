//! SageMaker metadata checks after shape validation. Nothing is fetched or executed.
use super::{Check, Fault, Fields};
use crate::raw::Raw;
use base64::{
    Engine, alphabet,
    engine::general_purpose::{GeneralPurpose, PAD},
};

pub(super) const EXPERIMENT: Check = Check {
    sites: &["sagemaker.CreateExperiment.check"],
    code: Some("ValidationException"),
    run: |input| lowercase(input, "ExperimentName"),
};

pub(super) const REPOSITORY: Check = Check {
    sites: &["sagemaker.CreateCodeRepository.check"],
    code: Some("ValidationException"),
    run: |input| lowercase(input, "CodeRepositoryName"),
};

pub(super) const LIFECYCLE: Check = Check {
    sites: &[
        "sagemaker.CreateNotebookInstanceLifecycleConfig.check",
        "sagemaker.UpdateNotebookInstanceLifecycleConfig.check",
    ],
    code: Some("ValidationException"),
    run: |input| lifecycle(input),
};

fn lowercase(input: &Fields, key: &str) -> Result<(), Fault> {
    if let Some(Raw::String(name)) = input.get(key)
        && name.to_lowercase() != *name
    {
        return Err(Fault::invalid(format!(
            "{key} must be lowercase in the simulator so the ARN keeps the name unchanged."
        )));
    }
    Ok(())
}

fn lifecycle(input: &Fields) -> Result<(), Fault> {
    lowercase(input, "NotebookInstanceLifecycleConfigName")?;
    // Match Go's base64.StdEncoding, including CR/LF and unused padding bits.
    const DECODER: GeneralPurpose = GeneralPurpose::new(
        &alphabet::STANDARD,
        PAD.with_decode_allow_trailing_bits(true),
    );
    for hook in ["OnCreate", "OnStart"] {
        let Some(Raw::Array(entries)) = input.get(hook) else {
            continue;
        };
        for entry in entries {
            if let Raw::Object(fields) = entry
                && let Some(Raw::String(content)) = fields.get("Content")
                && DECODER.decode(content.replace(['\r', '\n'], "")).is_err()
            {
                return Err(Fault::invalid(format!(
                    "{hook} Content must be a base64-encoded script."
                )));
            }
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn check(site: &str, mut input: Fields, expected: Option<&str>) {
        let original = input.clone();
        let result = crate::checks::apply(site, &mut input);
        assert_eq!(input, original);
        if let Some(message) = expected {
            let error = result.unwrap_err();
            assert_eq!(error.code.as_deref(), Some("ValidationException"));
            assert_eq!(error.fault.message, message);
        } else {
            result.unwrap();
        }
    }

    #[test]
    fn preserve_names_in_arns_and_check_names_before_content() {
        for (rule, key) in [
            (&EXPERIMENT, "ExperimentName"),
            (&REPOSITORY, "CodeRepositoryName"),
            (&LIFECYCLE, "NotebookInstanceLifecycleConfigName"),
        ] {
            for site in rule.sites {
                check(
                    site,
                    Fields::from([(key.into(), Raw::String("lower-01".into()))]),
                    None,
                );
                let mut input = Fields::from([(key.into(), Raw::String("Upper".into()))]);
                if rule.sites == LIFECYCLE.sites {
                    input.insert("OnStart".into(), entries("!"));
                }
                check(
                    site,
                    input,
                    Some(&format!(
                        "{key} must be lowercase in the simulator so the ARN keeps the name unchanged."
                    )),
                );
            }
        }
    }

    fn entries(content: &str) -> Raw {
        Raw::Array(vec![Raw::Object(Fields::from([(
            "Content".into(),
            Raw::String(content.into()),
        )]))])
    }

    #[test]
    fn validate_both_hooks_in_order_without_reencoding() {
        for site in LIFECYCLE.sites {
            let mut input = Fields::from([
                (
                    "NotebookInstanceLifecycleConfigName".into(),
                    Raw::String("testconfig".into()),
                ),
                ("OnCreate".into(), entries("Z\r\ng==")),
                ("OnStart".into(), entries("Zh==")),
            ]);
            check(site, input.clone(), None);
            input.insert("OnStart".into(), entries("Zg"));
            check(
                site,
                input.clone(),
                Some("OnStart Content must be a base64-encoded script."),
            );
            input.insert("OnCreate".into(), entries("invalid!"));
            check(
                site,
                input,
                Some("OnCreate Content must be a base64-encoded script."),
            );
        }
    }
}
