//! Transcribe stores inline vocabulary and filter entries only. The table
//! declarations supply READY and LastModifiedTime without running a job.
use super::{Check, Fault, Fields};

pub(super) const VOCABULARY: Check = Check {
    sites: &[
        "transcribe.CreateVocabulary.check",
        "transcribe.UpdateVocabulary.check",
    ],
    code: Some("BadRequestException"),
    run: |fields| inline_entries(fields, "Phrases"),
};

pub(super) const FILTER: Check = Check {
    sites: &[
        "transcribe.CreateVocabularyFilter.check",
        "transcribe.UpdateVocabularyFilter.check",
    ],
    code: Some("BadRequestException"),
    run: |fields| inline_entries(fields, "Words"),
};

fn inline_entries(fields: &Fields, member: &str) -> Result<(), Fault> {
    for name in [
        "VocabularyFileUri",
        "VocabularyFilterFileUri",
        "DataAccessRoleArn",
    ] {
        if fields.contains_key(name) {
            return Err(Fault::invalid(format!(
                "{name}: the simulator reads no file from Amazon S3."
            )));
        }
    }
    if !fields.contains_key(member) {
        return Err(Fault::invalid(format!(
            "{member} is required because files from Amazon S3 are not read by the simulator."
        )));
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::raw::Raw;

    #[test]
    fn create_and_update_require_inline_entries_before_any_mutation() {
        for (check, member, uri) in [
            (VOCABULARY, "Phrases", "VocabularyFileUri"),
            (FILTER, "Words", "VocabularyFilterFileUri"),
        ] {
            for site in check.sites {
                let mut fields = Fields::new();
                let missing = super::super::apply(site, &mut fields).unwrap_err();
                assert_eq!(missing.code.as_deref(), Some("BadRequestException"));
                assert_eq!(
                    missing.fault.message,
                    format!(
                        "{member} is required because files from Amazon S3 are not read by the simulator."
                    )
                );
                fields.insert(member.into(), Raw::Array(vec![Raw::String("demo".into())]));
                let inline = fields.clone();
                super::super::apply(site, &mut fields).unwrap();
                assert_eq!(fields, inline);
                for forbidden in ["DataAccessRoleArn", uri] {
                    fields.insert(forbidden.into(), Raw::String("unused".into()));
                    let original = fields.clone();
                    let refused = super::super::apply(site, &mut fields).unwrap_err();
                    assert_eq!(refused.code.as_deref(), Some("BadRequestException"));
                    assert_eq!(
                        refused.fault.message,
                        format!("{forbidden}: the simulator reads no file from Amazon S3.")
                    );
                    assert_eq!(fields, original);
                }
            }
        }
    }
}
