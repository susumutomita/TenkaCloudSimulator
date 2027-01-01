//! What private endpoints can connect to, and the states of a connection.
use crate::policy::equal_fold;

pub const SERVICE: &str = "Microsoft.Network/privateLinkServices";
/// The longest message to the owner of a service.
pub const MESSAGE: usize = 140;
/// The most IP configurations of a service.
pub const CONFIGURATIONS: usize = 8;
/// The most DNS zones of an endpoint.
pub const ZONES: usize = 5;

/// The documented sub-resources of a type of the catalog. A private link
/// service has none.
pub fn groups(kind: &str) -> &'static [&'static str] {
    match kind {
        "Microsoft.AppConfiguration/configurationStores" => &["configurationStores"],
        "Microsoft.ContainerRegistry/registries" => &["registry"],
        "Microsoft.DocumentDB/databaseAccounts" => &[
            "Sql",
            "SqlDedicated",
            "MongoDB",
            "Cassandra",
            "Gremlin",
            "Table",
            "Analytical",
        ],
        "Microsoft.EventHub/namespaces" | "Microsoft.ServiceBus/namespaces" => &["namespace"],
        "Microsoft.KeyVault/vaults" => &["vault"],
        "Microsoft.Storage/storageAccounts" => &[
            "blob",
            "blob_secondary",
            "table",
            "table_secondary",
            "queue",
            "queue_secondary",
            "file",
            "file_secondary",
            "web",
            "web_secondary",
            "dfs",
            "dfs_secondary",
        ],
        _ => &[],
    }
}

/// Whether the SKU of a target has no private endpoints.
pub fn without_endpoints(kind: &str, sku: &str) -> bool {
    let skus: &[&str] = match kind {
        "Microsoft.AppConfiguration/configurationStores" => &["Free"],
        "Microsoft.ContainerRegistry/registries" | "Microsoft.ServiceBus/namespaces" => {
            &["Basic", "Standard"]
        }
        "Microsoft.EventHub/namespaces" => &["Basic"],
        _ => &[],
    };
    skus.iter().any(|other| equal_fold(other, sku))
}

/// The written form of a new status: the letters of a known one, or those of
/// the status before.
pub fn status<'a>(before: &'a str, next: &'a str) -> &'a str {
    ["Approved", "Rejected", before]
        .into_iter()
        .rfind(|known| equal_fold(known, next))
        .unwrap_or(next)
}

/// Why the owner of a service cannot give a connection another status.
pub fn transition(before: &str, next: &str) -> Result<(), &'static str> {
    if next == before {
        Ok(())
    } else if next != "Approved" && next != "Rejected" {
        Err("The status of a private endpoint connection can be set to Approved or Rejected.")
    } else if before == "Rejected" {
        Err(
            "A rejected private endpoint connection cannot be approved. Remove it and create a new private endpoint.",
        )
    } else {
        Ok(())
    }
}

/// Whether the text can be the name of a host.
pub fn host_name(text: &str) -> bool {
    (1..=253).contains(&text.len())
        && text
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'.' | b'-' | b'_'))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_connection_is_approved_once() {
        assert_eq!(status("Pending", "approved"), "Approved");
        assert_eq!(status("Pending", "PENDING"), "Pending");
        assert_eq!(status("Pending", "other"), "other");
        for (before, next, allowed) in [
            ("Pending", "Approved", true),
            ("Pending", "Rejected", true),
            ("Approved", "Rejected", true),
            ("Rejected", "Rejected", true),
            ("Pending", "Pending", true),
            ("Rejected", "Approved", false),
            ("Approved", "Pending", false),
            ("Pending", "Disconnected", false),
        ] {
            assert_eq!(transition(before, next).is_ok(), allowed);
        }
    }

    #[test]
    fn targets_have_groups_and_skus() {
        assert_eq!(groups("Microsoft.KeyVault/vaults"), ["vault"]);
        assert!(groups(SERVICE).is_empty());
        assert!(without_endpoints(
            "Microsoft.ServiceBus/namespaces",
            "standard"
        ));
        assert!(!without_endpoints(
            "Microsoft.EventHub/namespaces",
            "Standard"
        ));
        assert!(!without_endpoints("Microsoft.KeyVault/vaults", "standard"));
        assert!(host_name("a.example") && !host_name("") && !host_name("*.example"));
    }
}
