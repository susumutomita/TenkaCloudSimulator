//! Field sets from internal/aws/wafv2_http.go at 0044818b.
type Keys = (&'static [&'static str], &'static [&'static str]);
pub(super) fn keys(op: &str) -> Option<Keys> {
    Some(match op {
        "CreateWebACL" => (
            &[
                "Name",
                "Scope",
                "Description",
                "DefaultAction",
                "Rules",
                "VisibilityConfig",
                "Tags",
            ],
            &["Name", "Scope", "DefaultAction", "VisibilityConfig"],
        ),
        "GetWebACL" => (&["Name", "Id", "Scope"], &["Name", "Id", "Scope"]),
        "UpdateWebACL" => (
            &[
                "Name",
                "Id",
                "Scope",
                "Description",
                "DefaultAction",
                "Rules",
                "VisibilityConfig",
                "LockToken",
            ],
            &[
                "Name",
                "Id",
                "Scope",
                "DefaultAction",
                "VisibilityConfig",
                "LockToken",
            ],
        ),
        "DeleteWebACL" => (
            &["Name", "Id", "Scope", "LockToken"],
            &["Name", "Id", "Scope", "LockToken"],
        ),
        "ListWebACLs" => (&["Scope", "NextMarker", "Limit"], &["Scope"]),
        "AssociateWebACL" => (&["ResourceArn", "WebACLArn"], &["ResourceArn", "WebACLArn"]),
        "DisassociateWebACL" => (&["ResourceArn"], &["ResourceArn"]),
        "GetWebACLForResource" => (&["ResourceArn"], &["ResourceArn"]),
        "ListResourcesForWebACL" => (&["WebACLArn", "ResourceType"], &["WebACLArn"]),
        "ListTagsForResource" => (&["ResourceARN"], &["ResourceARN"]),
        "GetRateBasedStatementManagedKeys" => (
            &["Scope", "WebACLName", "WebACLId", "RuleName"],
            &["Scope", "WebACLName", "WebACLId", "RuleName"],
        ),
        _ => return None,
    })
}
