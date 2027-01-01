//! The web ACL of a distribution. The emulator evaluates it and writes its log, but
//! it does not have every rule of the AWS managed rule groups. This decides what the
//! missing rules would block. Nothing here reads or writes anything.
use http::{HeaderMap, Uri};
use regex::Regex;
use serde_json::{Map, Value};
use std::{collections::BTreeMap, sync::LazyLock};

const KNOWN_INPUTS: &str = "AWSManagedRulesKnownBadInputsRuleSet";
pub const LOG_GROUPS: &str = "aws-waf-logs-";
pub const REDACTED: &str = "REDACTED";

struct Rule {
    name: &'static str,
    /// With the case that AWS uses in a label.
    parts: &'static [&'static str],
    pattern: Regex,
}

/// The rules of the group that the emulator does not have. AWS publishes examples of
/// what they match, not the patterns.
static RULES: LazyLock<[Rule; 3]> = LazyLock::new(|| {
    let rule = |name, parts, pattern: &str| Rule {
        name,
        parts,
        pattern: Regex::new(pattern).expect("a pattern of this program"),
    };
    [
        rule(
            "JavaDeserializationRCE",
            &["Header", "Body", "URIPath", "QueryString"],
            r"(?i)\(java\.lang\.runtime\)|getruntime\(\)\s*\.\s*exec|class\.module\.classloader",
        ),
        rule("ExploitablePaths", &["URIPath"], r"(?i)(^|/)web-inf(/|$)"),
        rule(
            "Log4JRCE",
            &["Header", "QueryString", "Body", "URIPath"],
            r"(?i)\$\{\s*(jndi\s*:|j?n?d?i?\$\{[^{}]*:)",
        ),
    ]
});

/// A rule that matches a request, with its label.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Match {
    pub name: String,
    pub label: String,
}

/// Decodes valid escapes once and keeps the others, as WAF does.
fn url_decode(text: &str) -> String {
    let text = text.replace('+', " ");
    let bytes = text.as_bytes();
    let mut out = Vec::with_capacity(bytes.len());
    let mut at = 0;
    while at < bytes.len() {
        let code = bytes.get(at + 1..at + 3).filter(|_| bytes[at] == b'%');
        let code = code.filter(|code| code.iter().all(u8::is_ascii_hexdigit));
        let code = code.and_then(|code| std::str::from_utf8(code).ok());
        match code.and_then(|code| u8::from_str_radix(code, 16).ok()) {
            Some(byte) => {
                out.push(byte);
                at += 3;
            }
            None => {
                out.push(bytes[at]);
                at += 1;
            }
        }
    }
    String::from_utf8_lossy(&out).into_owned()
}

fn header_text(value: &http::HeaderValue) -> String {
    String::from_utf8_lossy(value.as_bytes()).into_owned()
}

/// The rules that match a request, in the order of AWS. `body` is its first part.
pub fn matches(uri: &Uri, headers: &HeaderMap, body: &[u8]) -> Vec<Match> {
    let mut values = Vec::new();
    for (name, value) in headers.iter().filter(|(name, _)| *name != "host") {
        values.extend([name.as_str().to_owned(), header_text(value)]);
    }
    let parts: BTreeMap<&str, Vec<String>> = [
        ("Header", values),
        ("Body", vec![String::from_utf8_lossy(body).into_owned()]),
        ("URIPath", vec![uri.path().to_owned()]),
        (
            "QueryString",
            vec![uri.query().unwrap_or_default().to_owned()],
        ),
    ]
    .into_iter()
    .map(|(part, values)| {
        let forms = values.into_iter().flat_map(|value| {
            let once = url_decode(&value);
            let twice = url_decode(&once);
            [value, once, twice]
        });
        (part, forms.collect())
    })
    .collect();
    let mut matches = Vec::new();
    for rule in &*RULES {
        for part in rule.parts {
            if parts[part].iter().any(|value| rule.pattern.is_match(value)) {
                matches.push(Match {
                    name: format!("{}_{}", rule.name, part.to_uppercase()),
                    label: format!("awswaf:managed:aws:known-bad-inputs:{}_{part}", rule.name),
                });
            }
        }
    }
    matches
}

/// The actions of a rule by their names. The value is empty without a response of its
/// own.
type Actions = Map<String, Value>;

fn only_blocks(actions: &Actions) -> bool {
    actions.len() == 1
        && actions.get("Block").is_some_and(|settings| {
            settings.is_null() || settings.as_object().is_some_and(Map::is_empty)
        })
}

/// Whether a rule can end the evaluation other than by a refusal.
fn passes(actions: &Actions) -> bool {
    ["Allow", "Captcha", "Challenge"]
        .iter()
        .any(|name| actions.contains_key(*name))
}

fn actions(value: &Value) -> Actions {
    value.as_object().cloned().unwrap_or_default()
}

fn text<'a>(value: &'a Value, name: &str) -> &'a str {
    value[name].as_str().unwrap_or_default()
}

fn list(value: &Value) -> &[Value] {
    value.as_array().map_or(&[], Vec::as_slice)
}

/// The rule of the web ACL and the match that refuse a request. The emulator decides
/// about a request that an earlier rule could let pass, and about settings that Tenka
/// does not evaluate.
pub fn blocks(acl: &Value, matches: &[Match]) -> Option<(String, Match)> {
    let mut rules: Vec<_> = list(&acl["Rules"]).iter().collect();
    rules.sort_by_key(|rule| rule["Priority"].as_i64().unwrap_or(0));
    for rule in rules {
        let group = &rule["Statement"]["ManagedRuleGroupStatement"];
        if group.is_null() {
            let action = actions(&rule["Action"]);
            // A rule group of the account has no action here.
            if action.is_empty() || passes(&action) {
                break;
            }
            continue;
        }
        let mut stated: BTreeMap<&str, Actions> = list(&group["RuleActionOverrides"])
            .iter()
            .map(|one| (text(one, "Name"), actions(&one["ActionToUse"])))
            .collect();
        for excluded in list(&group["ExcludedRules"]) {
            let count = Actions::from_iter([("Count".to_owned(), Value::Null)]);
            stated.insert(text(excluded, "Name"), count);
        }
        let evaluated = text(group, "VendorName") == "AWS"
            && text(group, "Name") == KNOWN_INPUTS
            && group.get("ScopeDownStatement").is_none()
            && !actions(&rule["OverrideAction"]).contains_key("Count");
        for found in matches.iter().filter(|_| evaluated) {
            match stated.get(found.name.as_str()) {
                Some(action) if action.contains_key("Count") && !only_blocks(action) => {}
                Some(action) if !only_blocks(action) => return None, // It ends the evaluation.
                _ => return Some((text(rule, "Name").to_owned(), found.clone())),
            }
        }
        if stated.values().any(passes) {
            return None;
        }
    }
    None
}

/// Whether the filter of a logging configuration leaves the record of a refusal in
/// the log.
pub fn keeps(logging: &Value, label: &str) -> bool {
    let filter = &logging["LoggingFilter"];
    if filter.is_null() {
        return true;
    }
    for one in list(&filter["Filters"]) {
        let conditions = list(&one["Conditions"]);
        let met = conditions
            .iter()
            .filter(|condition| {
                text(&condition["ActionCondition"], "Action") == "BLOCK"
                    || condition["LabelNameCondition"]["LabelName"].as_str() == Some(label)
            })
            .count();
        if met == conditions.len() || met != 0 && text(one, "Requirement") == "MEETS_ANY" {
            return text(one, "Behavior") == "KEEP";
        }
    }
    text(filter, "DefaultBehavior") == "KEEP"
}

/// What a log record tells about a refused request.
pub struct Refused<'a> {
    pub method: &'a str,
    pub uri: &'a Uri,
    pub headers: &'a HeaderMap,
    /// The IP address of the viewer.
    pub viewer: String,
    pub distribution: &'a str,
    pub id: &'a str,
    /// In milliseconds since 1970.
    pub at: i64,
}

/// The log record of a refused request, without the fields that the web ACL or its
/// logging configuration protects.
pub fn record(
    request: &Refused<'_>,
    arn: &str,
    acl: &Value,
    logging: &Value,
    rule: &str,
    found: &Match,
) -> Value {
    let mut uri = request.uri.path();
    let mut query = request.uri.query().unwrap_or_default();
    let mut method = request.method;
    let mut hidden: Vec<String> = Vec::new();
    for field in list(&logging["RedactedFields"]) {
        let has = |name: &str| !field[name].is_null();
        if has("SingleHeader") {
            hidden.push(text(&field["SingleHeader"], "Name").to_lowercase());
        } else if has("UriPath") {
            uri = REDACTED;
        } else if has("QueryString") {
            query = REDACTED;
        } else if has("Method") {
            method = REDACTED;
        }
    }
    for protection in list(&acl["DataProtectionConfig"]["DataProtections"]) {
        let field = &protection["Field"];
        match text(field, "FieldType") {
            "SINGLE_HEADER" => {
                let keys = list(&field["FieldKeys"]).iter().filter_map(Value::as_str);
                hidden.extend(keys.map(str::to_lowercase));
            }
            "SINGLE_COOKIE" => hidden.push("cookie".into()),
            "SINGLE_QUERY_ARGUMENT" | "QUERY_STRING" => query = REDACTED,
            _ => {}
        }
    }
    let pair = |name: &str, value: String| {
        let value = if hidden.iter().any(|one| one == name) {
            REDACTED.into()
        } else {
            value
        };
        serde_json::json!({"name": name, "value": value})
    };
    let mut rest: Vec<(&str, String)> = request
        .headers
        .iter()
        .filter(|(name, _)| *name != "host")
        .map(|(name, value)| (name.as_str(), header_text(value)))
        .collect();
    rest.sort_by_key(|(name, _)| *name);
    let host = request.headers.get("host").map(header_text);
    let mut headers = vec![pair("host", host.unwrap_or_default())];
    headers.extend(rest.into_iter().map(|(name, value)| pair(name, value)));
    serde_json::json!({
        "timestamp": request.at, "formatVersion": 1, "webaclId": arn,
        "terminatingRuleId": rule, "terminatingRuleType": "MANAGED_RULE_GROUP", "action": "BLOCK",
        "terminatingRuleMatchDetails": [], "nonTerminatingMatchingRules": [], "rateBasedRuleList": [],
        "httpSourceName": "CF", "httpSourceId": request.distribution,
        "ruleGroupList": [{
            "ruleGroupId": format!("AWS#{KNOWN_INPUTS}"),
            "terminatingRule": {"ruleId": found.name, "action": "BLOCK"},
            "nonTerminatingMatchingRules": [], "excludedRules": null,
        }],
        "labels": [{"name": found.label}],
        "httpRequest": {
            "clientIp": request.viewer, "country": "-", "headers": headers, "uri": uri,
            "args": query, "httpVersion": "HTTP/1.1", "httpMethod": method, "requestId": request.id,
        },
    })
}

// Parts of a log record of the emulator. A quotation mark in a value has a backslash,
// so no viewer can write one of these.
static SOURCE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r#""httpSourceName":"CF","httpSourceId":"([A-Z0-9]{1,64})""#).expect("a pattern")
});
static HOST: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r#"\{"name":"host","value":"127\.0\.0\.1(:[0-9]+)?"\}"#).expect("a pattern")
});
static REQUEST: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r#",?\{"name":"x-amz-cf-id","value":"([0-9a-f]{32})"\}"#).expect("a pattern")
});
static LOCAL_HOST: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r#"(,?)\{"(?:ruleId|name)":"(?:[^"]*#)?(?:awswaf:managed:aws:known-bad-inputs:)?(?i:Host_localhost_HEADER)"(?:,"action":"COUNT")?\}(,?)"#).expect("a pattern")
});

/// Gives a log record of the emulator the host name and the ID of the request. The
/// rule for the host localhost counts only the emulator's address. A redacted host
/// stays so.
pub fn name_record(record: &str) -> String {
    use regex::{Captures, NoExpand};
    let Some(source) = SOURCE.captures(record) else {
        return record.to_owned();
    };
    let no_host = format!(r#"{{"name":"host","value":"{REDACTED}"}}"#);
    if !HOST.is_match(record) && !record.contains(&no_host) {
        return record.to_owned();
    }
    let name = super::names::name(&source[1]);
    let host = format!(r#"{{"name":"host","value":"{name}"}}"#);
    let named = HOST.replace_all(record, NoExpand(&host));
    let named = LOCAL_HOST.replace_all(&named, |found: &Captures<'_>| {
        let between = !found[1].is_empty() && !found[2].is_empty();
        if between { "," } else { "" }
    });
    let Some(request) = REQUEST.captures(&named).map(|found| found[1].to_owned()) else {
        return named.into_owned();
    };
    let start = r#""httpRequest":{"#;
    REQUEST.replace_all(&named, NoExpand("")).replacen(
        start,
        &format!(r#"{start}"requestId":"{request}","#),
        1,
    )
}

/// Whether a request reads the events of a log of WAF.
pub fn reads_records(target: &str, body: &[u8]) -> bool {
    let operation = target.strip_prefix("Logs_20140328.");
    let asked: Value = serde_json::from_slice(body).unwrap_or_default();
    matches!(operation, Some("FilterLogEvents" | "GetLogEvents"))
        && (text(&asked, "logGroupName").starts_with(LOG_GROUPS)
            || text(&asked, "logGroupIdentifier").contains(LOG_GROUPS))
}

/// Corrects the records in an answer of CloudWatch Logs.
pub fn name_records(answer: Vec<u8>) -> Vec<u8> {
    let Ok(mut page) = serde_json::from_slice::<Value>(&answer) else {
        return answer;
    };
    let Some(events) = page["events"].as_array_mut() else {
        return answer;
    };
    for event in events {
        if let Some(message) = event["message"].as_str() {
            event["message"] = name_record(message).into();
        }
    }
    page.to_string().into_bytes()
}

#[test]
fn a_managed_rule_blocks_what_no_other_rule_lets_pass() {
    let headers = HeaderMap::from_iter([(
        http::header::USER_AGENT,
        http::HeaderValue::from_static("%24%7Bjndi:ldap://x%7D"),
    )]);
    let found = matches(
        &"/a?b=${j${x:n}di:}".parse().unwrap_or_default(),
        &headers,
        b"",
    );
    assert_eq!(found[0].name, "Log4JRCE_HEADER");
    assert!(matches(&"/a".parse().unwrap(), &HeaderMap::new(), b"web-inf/").is_empty());
    let group = |more: &str| {
        serde_json::from_str::<Value>(&format!(
            r#"{{"Name":"known","Priority":2,"OverrideAction":{{"None":{{}}}},"Statement":{{"ManagedRuleGroupStatement":{{"VendorName":"AWS","Name":"{KNOWN_INPUTS}"{more}}}}}}}"#
        ))
        .unwrap()
    };
    let acl = |rules: &[Value]| serde_json::json!({"Rules": rules});
    let plain = group("");
    assert_eq!(
        blocks(&acl(std::slice::from_ref(&plain)), &found)
            .unwrap()
            .0,
        "known"
    );
    let passing =
        serde_json::json!({"Name":"first","Priority":1,"Action":{"Allow":{}},"Statement":{}});
    assert!(blocks(&acl(&[plain, passing]), &found).is_none());
    let counted = group(r#","ExcludedRules":[{"Name":"Log4JRCE_HEADER"}]"#);
    assert_eq!(blocks(&acl(&[counted]), &found[..1]), None);
}

#[test]
fn a_record_of_the_emulator_gets_the_name_and_the_id() {
    let record = r#"{"httpSourceName":"CF","httpSourceId":"EA1","labels":[{"name":"a"},{"name":"awswaf:managed:aws:known-bad-inputs:Host_Localhost_Header"}],"httpRequest":{"headers":[{"name":"host","value":"127.0.0.1:4001"},{"name":"x-amz-cf-id","value":"0123456789abcdef0123456789abcdef"}]}}"#;
    assert_eq!(
        name_record(record),
        r#"{"httpSourceName":"CF","httpSourceId":"EA1","labels":[{"name":"a"}],"httpRequest":{"requestId":"0123456789abcdef0123456789abcdef","headers":[{"name":"host","value":"ea1.cloudfront.net"}]}}"#
    );
    assert_eq!(name_record("{}"), "{}");
}
