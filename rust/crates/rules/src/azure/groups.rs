//! Local resource group constraints. Only the ASCII subset of ARM names is served.
pub fn valid_name(name: &str) -> bool {
    (1..=90).contains(&name.len())
        && !name.ends_with('.')
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"-._()".contains(&b))
}
pub fn supported(location: &str) -> bool {
    matches!(
        location,
        "eastus"
            | "eastus2"
            | "westus2"
            | "westeurope"
            | "northeurope"
            | "japaneast"
            | "japanwest"
            | "southeastasia"
    )
}
