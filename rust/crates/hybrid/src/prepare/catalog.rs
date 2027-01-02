//! The versions of the managed rule groups of AWS WAF, from the changelog of
//! 2026: https://docs.aws.amazon.com/waf/latest/developerguide/aws-managed-rule-groups-changelog.html
use super::{Preparation, untold};
use crate::{clock::Ctx, provision::RuleVersion};
use serde_json::json;

const VERSIONS: [(&str, &[&str]); 8] = [
    (
        "AWSManagedRulesCommonRuleSet",
        &[
            "1.16", "1.17", "1.18", "1.19", "1.20", "1.21", "1.22", "1.23",
        ],
    ),
    (
        "AWSManagedRulesKnownBadInputsRuleSet",
        &["1.24", "1.25", "1.26", "1.27", "1.28", "1.29"],
    ),
    (
        "AWSManagedRulesSQLiRuleSet",
        &["1.3", "2.0", "2.3", "2.4", "2.5"],
    ),
    ("AWSManagedRulesLinuxRuleSet", &["2.5", "2.6"]),
    ("AWSManagedRulesUnixRuleSet", &["3.0", "3.1", "3.2", "3.3"]),
    ("AWSManagedRulesWordPressRuleSet", &["1.3"]),
    ("AWSManagedRulesPHPRuleSet", &["2.6"]),
    ("AWSManagedRulesWindowsRuleSet", &["2.8"]),
];

/// Whether AWS has this version.
fn real(version: &RuleVersion) -> bool {
    let number = version.version.strip_prefix("Version_");
    version.vendor == "AWS"
        && VERSIONS.iter().any(|(name, versions)| {
            *name == version.name && number.is_some_and(|number| versions.contains(&number))
        })
}

impl Preparation {
    /// A version of a managed rule group that AWS has and the emulator does not. The
    /// emulator judges every other version itself.
    pub(super) fn lacks_rule_version(
        &self,
        ctx: &Ctx,
        region: &str,
        version: &RuleVersion,
    ) -> crate::provision::Result<bool> {
        if !real(version) {
            return Ok(false);
        }
        let input = json!({"VendorName": version.vendor, "Name": version.name,
            "Scope": version.scope});
        let known = self
            .emulator
            .json(
                ctx,
                region,
                "wafv2",
                "application/x-amz-json-1.1",
                "AWSWAF_20190729.ListAvailableManagedRuleGroupVersions",
                &input,
            )
            .map_err(untold)?;
        let mut versions = known["Versions"].as_array().into_iter().flatten();
        Ok(!versions.any(|one| one["Name"] == *version.version))
    }
}

#[test]
fn only_a_version_of_aws_can_be_missing() {
    let version = |vendor: &str, version: &str| RuleVersion {
        scope: "REGIONAL".into(),
        vendor: vendor.into(),
        name: "AWSManagedRulesPHPRuleSet".into(),
        version: version.into(),
    };
    assert!(real(&version("AWS", "Version_2.6")));
    for (vendor, text) in [
        ("AWS", "2.6"),
        ("AWS", ""),
        ("AWS", "Version_9"),
        ("Me", "Version_2.6"),
    ] {
        assert!(!real(&version(vendor, text)), "{vendor} {text}");
    }
}
