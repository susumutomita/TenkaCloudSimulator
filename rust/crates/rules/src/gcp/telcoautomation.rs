//! Public blueprint metadata for a validated project and location.
//! The REST adapter owns path checks, permissions and pagination.

use alloc::{format, string::String};

pub const SOURCE: &str = "local-example";

#[derive(Debug, PartialEq, Eq)]
pub struct PublicBlueprint {
    pub name: String,
    pub display_name: &'static str,
    pub description: &'static str,
    pub source_provider: &'static str,
}

pub fn public_blueprints_parent(project: &str, location: &str) -> String {
    format!("projects/{project}/locations/{location}/publicBlueprints")
}

pub fn list_public_blueprints(parent: &str) -> [PublicBlueprint; 1] {
    [PublicBlueprint {
        name: format!("{parent}/{SOURCE}"),
        display_name: "Local example",
        description: "An editable ConfigMap for local review. No deployment target.",
        source_provider: "TenkaCloud Simulator",
    }]
}

pub fn get_public_blueprint(parent: &str, id: &str) -> Result<PublicBlueprint, &'static str> {
    if id != SOURCE {
        return Err("Public blueprint not found.");
    }
    let [item] = list_public_blueprints(parent);
    Ok(item)
}
