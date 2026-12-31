//! Apply the Go catalog's service-specific input model corrections during
//! binding. The original SDK export remains available to source inventories.
use crate::model::Model;
use anyhow::Result;
mod ec2;
#[cfg(test)]
mod tests;

pub fn apply(service: &str, model: &mut Model) -> Result<()> {
    match service {
        "ec2" => ec2::bind(model)?,
        "managedblockchain" => replace(
            model,
            "ArnString",
            r"^arn:.+:.+:.+:.+:.+",
            r"^arn:.+:.+:.+:.*:.+",
        ),
        "marketplace-catalog" => {
            replace(model, "NextToken", r"^[\w+=.:@\-\/]$", r"^[\w+=.:@\-\/]+$");
            replace(
                model,
                "EntityType",
                r"^[a-zA-Z]+$",
                r"^[a-zA-Z]+(@[0-9]+\.[0-9]+)?$",
            );
            replace(model, "ChangeName", r"^[a-zA-Z]$", r"^[a-zA-Z]+$");
        }
        "appsync" => replace(model, "MappingTemplate", r"^.*$", r"(?s)^.*$"),
        "forecast" => forecast(model),
        "ivs" | "ivs-realtime" | "ivschat" => {
            fragment(model, "ResourceArn", r":[a-z-]/", r":[a-z-]+/")
        }
        "codeguru-reviewer" => fragment(
            model,
            "Arn",
            r":[a-z-]+:[\w-]+$",
            r":([a-z-]+|[a-z-]+:[\w-]+:[a-z-]+):[\w-]+$",
        ),
        _ => return Ok(()),
    }
    model.validate()
}

fn replace(model: &mut Model, name: &str, old: &str, new: &str) {
    if let Some(shape) = model.shapes.get_mut(name)
        && shape.pattern.as_deref() == Some(old)
    {
        shape.pattern = Some(new.into());
    }
}

fn fragment(model: &mut Model, name: &str, old: &str, new: &str) {
    if let Some(pattern) = model.shapes.get_mut(name).and_then(|s| s.pattern.as_mut()) {
        *pattern = pattern.replacen(old, new, 1);
    }
}

fn forecast(model: &mut Model) {
    // Role ARNs and filter values share the SDK's Forecast ARN shape.
    // Copy its length limits without changing ordinary ARN validation.
    if let Some(mut role) = model.shapes.get("Arn").cloned() {
        let mut value = role.clone();
        role.pattern = Some(r"^arn:([a-z\d-]+):iam::[0-9]{12}:role/.+$".into());
        value.pattern = None;
        model.shapes.insert("ForecastIAMRoleArn".into(), role);
        model.shapes.insert("ForecastFilterValue".into(), value);
    }
    for (shape, member, target) in [
        ("S3Config", "RoleArn", "ForecastIAMRoleArn"),
        ("EncryptionConfig", "RoleArn", "ForecastIAMRoleArn"),
        ("Filter", "Value", "ForecastFilterValue"),
    ] {
        if let Some(m) = model
            .shapes
            .get_mut(shape)
            .and_then(|s| s.members.get_mut(member))
            && m.shape == "Arn"
        {
            m.shape = target.into();
        }
    }
    replace(
        model,
        "Frequency",
        r"^Y|M|W|D|H|30min|15min|10min|5min|1min$",
        r"^([1-9][0-9]?)?(Y|M|W|D|H)$|^[1-9][0-9]?min$",
    );
}
