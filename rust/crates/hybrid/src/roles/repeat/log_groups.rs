//! The log groups that a request names. The emulator names none of them in its refusal.
use super::{
    Asked,
    members::{hides_form, only_members, read, text, texts},
    refusal::Need,
};
use regex::Regex;
use std::sync::LazyLock;

/// The operations that AWS allows for each log group.
const SEVERAL: [&str; 3] = [
    "logs:StartQuery",
    "logs:DescribeFieldIndexes",
    "logs:DescribeIndexPolicies",
];

/// The region and the account of an ARN of CloudWatch Logs are there, and this is the
/// rest of it.
fn rest_of(arn: &str) -> Option<&str> {
    let (region, rest) = arn.strip_prefix("arn:aws:logs:")?.split_once(':')?;
    let (account, rest) = rest.split_once(':')?;
    let place = |byte: u8| byte.is_ascii_lowercase() || byte.is_ascii_digit() || byte == b'-';
    let formed = !region.is_empty()
        && region.bytes().all(place)
        && !account.is_empty()
        && account.bytes().all(|byte| byte.is_ascii_digit());
    formed.then_some(rest)
}

fn is_group(arn: &str) -> bool {
    let name = rest_of(arn).and_then(|rest| rest.strip_prefix("log-group:"));
    name.is_some_and(|name| !name.is_empty() && !name.contains([':', '*']))
}

/// Whether the refusal has the resource of an operation without a log group, which also
/// stands for one that can be about several.
pub fn unnamed(need: &Need) -> bool {
    need.is_any(&SEVERAL) && rest_of(&need.resource) == Some("log-group::log-stream:")
}

/// Whether a policy names the resource with ":*" at its end. The emulator leaves that
/// out for a log group, so it misses a permission that has it. In AWS, only three
/// operations go without it:
/// https://docs.aws.amazon.com/AmazonCloudWatch/latest/logs/iam-access-control-overview-cwl.html
pub fn has_streams(need: &Need) -> bool {
    let plain = [
        "logs:ListTagsForResource",
        "logs:TagResource",
        "logs:UntagResource",
    ];
    need.action.starts_with("logs:") && !need.is_any(&plain) && is_group(&need.resource)
}

/// A query that names its log groups itself. Its command follows any kind of space, also
/// one that ends a line only for some.
static OWN_SOURCE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"(?im)(^|[|(\x{b}-\x{1f}\x{7f}-\x{9f}\p{Zl}\p{Zp}])[\t\n\x0c\r \p{Z}\p{Cc}\p{Cf}\p{Co}]*source(?-u:\b)")
        .expect("a valid pattern")
});

fn about(name: &str) -> bool {
    let name = name.to_lowercase();
    name.contains("loggroup") || name.contains("query")
}

fn label(name: &str) -> bool {
    let part = |byte: u8| byte.is_ascii_alphanumeric() || b"_./#-".contains(&byte);
    (1..=512).contains(&name.len()) && name.bytes().all(part)
}

/// The ARNs of the log groups that a request names, or none if it can be about others.
pub fn of(asked: &Asked<'_>, account: &str) -> Vec<String> {
    if !asked.query().is_empty() {
        return Vec::new();
    }
    named(asked.body, asked.region(), account).unwrap_or_default()
}

fn named(body: &[u8], region: &str, account: &str) -> Option<Vec<String>> {
    let json = read(body)?;
    let members = only_members(&json)?;
    if hides_form(body, about) {
        return None;
    }
    let mut groups = Vec::new();
    for (name, value) in members {
        let stated = text(value).map(|one| vec![one]).or_else(|| texts(value));
        let Some(stated) = stated else {
            if about(name) {
                return None;
            }
            continue;
        };
        match (name, &stated[..]) {
            ("queryString", [query]) if !OWN_SOURCE.is_match(query) => {}
            ("queryLanguage", ["CWLI"]) => {}
            ("logGroupName" | "logGroupNames" | "logGroupIdentifiers", stated) => {
                for one in stated {
                    let arn = one.strip_suffix(":*").unwrap_or(one);
                    if name == "logGroupIdentifiers" && is_group(arn) {
                        groups.push(arn.into());
                    } else if label(one) {
                        groups.push(format!("arn:aws:logs:{region}:{account}:log-group:{one}"));
                    } else {
                        return None;
                    }
                }
            }
            _ if about(name) => return None,
            _ => {}
        }
    }
    Some(groups)
}

#[test]
fn a_query_names_its_log_groups_or_nothing_is_known() {
    let arn = |name: &str| format!("arn:aws:logs:eu-west-1:1:log-group:{name}");
    let of = |body: &str| named(body.as_bytes(), "eu-west-1", "1");
    let query = r#""queryString":"fields @message | limit 5","startTime":1"#;
    let both = format!(
        r#"{{{query},"logGroupIdentifiers":["a/b","{}:*"]}}"#,
        arn("c")
    );
    assert_eq!(of(&both), Some(vec![arn("a/b"), arn("c")]));
    assert_eq!(of(&format!("{{{query}}}")), Some(vec![]));
    for other in [
        r#"{"logGroupName":"a","queryString":"SOURCE 'b' | limit 1"}"#,
        r#"{"logGroupName":"a","queryString":"x |\u0085source b"}"#,
        r#"{"logGroupName":"a","queryLanguage":"SQL"}"#,
        r#"{"logGroupName":"a","logGroupName":"b"}"#,
        r#"{"logGroupName":"a*"}"#,
        r#"{"logGroupName":"a","LogGroupNames":["b"]}"#,
        r#"{"logGroupName":"a","x":"&logGroup%4eame=b"}"#,
        "[]",
    ] {
        assert_eq!(of(other), None, "{other}");
    }
    assert!(of(r#"{"logGroupName":"a","queryString":"sources | resource"}"#).is_some());
}
