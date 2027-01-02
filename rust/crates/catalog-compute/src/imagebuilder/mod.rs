//! Distribution configuration metadata. No build or distribution is started.
use tenka_sim_aws_catalog::{
    attach::{Attachment, Checked, Hook, fault},
    dispatch::Fields,
    raw::Raw,
};

pub(super) const HOOKS: &[Attachment] = &[(
    "imagebuilder.CreateDistributionConfiguration.check",
    Hook::Check(name),
)];

fn name(input: &mut Fields) -> Checked {
    if let Some(Raw::String(value)) = input.get("name")
        && (value.is_empty()
            || !value
                .bytes()
                .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || matches!(c, b'-' | b'_')))
    {
        return Err(fault(
            "validation",
            "InvalidRequestException",
            "The simulator requires lowercase Image Builder names without spaces so the ARN keeps the name unchanged.",
        ));
    }
    Ok(())
}
