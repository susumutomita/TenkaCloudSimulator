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

// Field names, required flags and wire types extracted from wafv2_types.go
// and wafv2_http.go (0044818b). Keep the Go names for diagnostic messages.
pub(super) fn schema(kind: &str) -> &'static [(&'static str, &'static str, bool)] {
    match kind {
        "WAFAction" => &[
            ("Allow", "WAFEmpty", false),
            ("Block", "WAFEmpty", false),
            ("Count", "WAFEmpty", false),
        ],
        "WAFVisibility" => &[
            ("SampledRequestsEnabled", "bool", true),
            ("CloudWatchMetricsEnabled", "bool", true),
            ("MetricName", "string", true),
        ],
        "WAFTransformation" => &[("Priority", "int", true), ("Type", "string", true)],
        "WAFBody" => &[("OversizeHandling", "string", true)],
        "WAFField" => &[("UriPath", "WAFEmpty", false), ("Body", "WAFBody", false)],
        "WAFByteMatch" => &[
            ("SearchString", "string", true),
            ("FieldToMatch", "WAFField", true),
            ("PositionalConstraint", "string", true),
            ("TextTransformations", "[]WAFTransformation", true),
        ],
        "WAFSQLiMatch" => &[
            ("FieldToMatch", "WAFField", true),
            ("TextTransformations", "[]WAFTransformation", true),
            ("SensitivityLevel", "string", false),
        ],
        "WAFAnd" => &[("Statements", "[]WAFStatement", true)],
        "WAFRateBased" => &[
            ("Limit", "int64", true),
            ("EvaluationWindowSec", "int64", false),
            ("AggregateKeyType", "string", true),
            ("ScopeDownStatement", "WAFStatement", false),
        ],
        "WAFStatement" => &[
            ("AndStatement", "WAFAnd", false),
            ("ByteMatchStatement", "WAFByteMatch", false),
            ("RateBasedStatement", "WAFRateBased", false),
            ("SqliMatchStatement", "WAFSQLiMatch", false),
        ],
        "WAFRule" => &[
            ("Name", "string", true),
            ("Priority", "int", true),
            ("Statement", "WAFStatement", true),
            ("Action", "WAFAction", true),
            ("VisibilityConfig", "WAFVisibility", true),
        ],
        "WAFTag" => &[("Key", "string", true), ("Value", "string", true)],
        "WAFWebACL" => &[
            ("Name", "string", true),
            ("Id", "string", true),
            ("ARN", "string", true),
            ("Description", "string", false),
            ("DefaultAction", "WAFAction", true),
            ("Rules", "[]WAFRule", true),
            ("VisibilityConfig", "WAFVisibility", true),
            ("Capacity", "int", true),
        ],
        "wafRequest" => &[
            ("Tags", "[]WAFTag", false),
            ("ResourceARN", "string", false),
            ("Name", "string", false),
            ("Id", "string", false),
            ("Scope", "string", false),
            ("Description", "string", false),
            ("DefaultAction", "WAFAction", false),
            ("Rules", "[]WAFRule", false),
            ("VisibilityConfig", "WAFVisibility", false),
            ("LockToken", "string", false),
            ("NextMarker", "string", false),
            ("Limit", "int", false),
            ("ResourceArn", "string", false),
            ("WebACLArn", "string", false),
            ("ResourceType", "string", false),
            ("WebACLName", "string", false),
            ("WebACLId", "string", false),
            ("RuleName", "string", false),
        ],
        _ => &[],
    }
}
