//! Amazon Location map definitions. Map tiles are not fetched.
use tenka_sim_aws_catalog::{
    attach::{Attachment, Checked, Hook, fault},
    dispatch::Fields,
    lookup::lookup_path,
    raw::Raw,
};

pub(super) const HOOKS: &[Attachment] = &[
    ("location.CreateMap.check", Hook::Check(style)),
    ("location.UpdateMap.check", Hook::Check(pricing)),
];

fn pricing(input: &mut Fields) -> Checked {
    if let Some(plan) = input.get("PricingPlan")
        && !matches!(plan,Raw::String(value) if value=="RequestBasedUsage")
    {
        return Err(fault(
            "validation",
            "ValidationException",
            "PricingPlan is no longer used; the only allowed value is RequestBasedUsage.",
        ));
    }
    Ok(())
}

fn style(input: &mut Fields) -> Checked {
    pricing(input)?;
    if let Some(Raw::String(style)) = lookup_path(input, "Configuration.Style")
        && let Some(provider) = ["Esri", "Here", "Grab", "OpenData"]
            .into_iter()
            .find(|name| style.contains(name))
    {
        input.insert("DataSource".into(), Raw::String(provider.into()));
        return Ok(());
    }
    Err(fault(
        "validation",
        "ValidationException",
        "Map styles must name the Esri, Here, Grab or OpenData data provider.",
    ))
}
