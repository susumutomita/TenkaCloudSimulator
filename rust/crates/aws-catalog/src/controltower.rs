//! Public baseline descriptions in the order of ctBaselines in controltower_baselines.go.
//! A baseline definition is regional. It has no account or enabled state.
use crate::{
    attach::{Attachment, Hook, generic},
    dispatch::Fields,
    raw::Raw,
};

// Only these two reads have no additional Control Tower preflight actions.
// The generic catalog still handles the normal request checks and projection.
// Leave enabled baselines, landing zones and their operations unregistered.
pub(crate) const HOOKS: &[Attachment] = &[
    ("controltower.ListBaselines", Hook::Handle(generic)),
    ("controltower.GetBaseline", Hook::Handle(generic)),
    (
        "controltower.Resources.baseline.supplied",
        Hook::Supplied(|_| {
            Ok(BASELINES
                .iter()
                .map(|&(id, name, description)| {
                    Fields::from([
                        ("id".into(), Raw::String(id.into())),
                        ("name".into(), Raw::String(name.into())),
                        ("description".into(), Raw::String(description.into())),
                    ])
                })
                .collect())
        }),
    ),
];

const BASELINES: &[(&str, &str, &str)] = &[
    (
        "4T4HA1KMO10S6311",
        "AuditBaseline",
        "Sets up resources to monitor security and compliance of accounts in your organization.",
    ),
    (
        "J8HX46AHS5MIKQPD",
        "LogArchiveBaseline",
        "Sets up a central repository for logs of API activities and resource configurations from accounts in your organization.",
    ),
    (
        "LN25R72TTG6IGPTQ",
        "IdentityCenterBaseline",
        "Sets up shared resources for AWS Identity Center, which prepares the AWSControlTowerBaseline to set up Identity Center access for accounts.",
    ),
    (
        "17BSJV3IGJ2QSGA2",
        "AWSControlTowerBaseline",
        "Sets up resources and mandatory controls for member accounts within the target OU, required for AWS Control Tower governance.",
    ),
    (
        "3WPD0NA6TJ9AOMU2",
        "BackupCentralVaultBaseline",
        "Sets up central AWS Backup vault in your organization.",
    ),
    (
        "H6C5JFCJJ3CPU3J5",
        "BackupAdminBaseline",
        "Sets up delegated admin and AWS Backup Audit Manager.",
    ),
    (
        "APO9ATVPBKFRRGLK",
        "BackupBaseline",
        "Sets up local Backup vault and attach Backup policy.",
    ),
];
