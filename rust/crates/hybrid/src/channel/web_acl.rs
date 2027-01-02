//! Changes the settings of a web ACL that a stack already has, through the WAF API of
//! the emulator. The web ACL itself belongs to the CloudFormation of the emulator.
use super::{
    Channel,
    asks::{StackAction, about},
    request::{ANSWERS, Attributes, CustomRequest},
};
use crate::{
    clock::Ctx,
    provision::{WEB_ACL_SETTINGS_SUFFIX, Word, new_fault},
};
use anyhow::{Context, Result, bail};
use base64::{Engine, engine::general_purpose::STANDARD};
use regex::Regex;
use serde::Deserialize;
use serde_json::{Map, Number, Value, json};
use std::{cmp::Ordering, collections::BTreeSet, sync::LazyLock};

pub(super) const INCOMPLETE: &str = "the answer of the AWS Emulator is incomplete";
const WEB_ACL: &str = "AWS::WAFv2::WebACL";
const READS: &str = "GetWebACL";
const CHANGES: &str = "UpdateWebACL";
const FIELD: &str = "WebACLArn";

static ARN: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^arn:aws:wafv2:([a-z0-9-]+):[0-9]{12}:(global|regional)/webacl/([A-Za-z0-9_-]{1,128})/([0-9a-f-]{36})$")
        .expect("the pattern is valid")
});
static REFERENCE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^[A-Za-z0-9_-]{1,128}\|([0-9a-f-]{36})\|(?:CLOUDFRONT|REGIONAL)$")
        .expect("the pattern is valid")
});

/// What identifies a web ACL for the WAF API.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) struct Acl {
    name: String,
    id: String,
    scope: &'static str,
}

impl Acl {
    /// None for another text than the ARN of a web ACL in this Region.
    pub(super) fn parse(region: &str, arn: &str) -> Option<Self> {
        let parts = ARN.captures(arn).filter(|parts| &parts[1] == region)?;
        Some(Self {
            name: parts[3].into(),
            id: parts[4].into(),
            scope: match &parts[2] {
                "global" => "CLOUDFRONT",
                _ => "REGIONAL",
            },
        })
    }

    fn reference(&self) -> String {
        format!("{}|{}|{}", self.name, self.id, self.scope)
    }

    fn fields(&self) -> Map<String, Value> {
        let fields = [
            ("Name", self.name.as_str()),
            ("Id", &self.id),
            ("Scope", self.scope),
        ];
        fields
            .map(|(name, value)| (name.to_owned(), value.into()))
            .into_iter()
            .collect()
    }
}

/// The members of the WAF API that are numbers and booleans. CloudFormation sends both
/// to a custom resource as text.
const NUMBERS: [&str; 9] = [
    "AsnList",
    "EvaluationWindowSec",
    "FailureCodes",
    "ImmunityTime",
    "Limit",
    "Priority",
    "ResponseCode",
    "Size",
    "SuccessCodes",
];
const FLAGS: [&str; 6] = [
    "CloudWatchMetricsEnabled",
    "EnableMachineLearning",
    "EnableRegexInPath",
    "ExcludeRateBasedDetails",
    "ExcludeRuleMatchDetails",
    "SampledRequestsEnabled",
];

/// The property of a template as the WAF API takes it. A text that is no number stays,
/// and WAF refuses it.
fn as_input(name: &str, value: Value) -> Value {
    match value {
        Value::String(text) => {
            if let Some(number) = text.parse::<i64>().ok().filter(|_| NUMBERS.contains(&name)) {
                return number.into();
            }
            let on = text.eq_ignore_ascii_case("true");
            if FLAGS.contains(&name) && (on || text.eq_ignore_ascii_case("false")) {
                return on.into();
            }
            Value::String(text)
        }
        Value::Array(items) => items.into_iter().map(|one| as_input(name, one)).collect(),
        Value::Object(members) => {
            let plain = members
                .get("SearchString")
                .is_some_and(|one| !one.is_null());
            let adapt = |(name, item): (String, Value)| {
                // A custom response body can have any name, but it is no text.
                match (name.as_str(), as_input(&name, item)) {
                    ("Arn", item @ Value::String(_)) => ("ARN".into(), item),
                    ("SearchString", Value::String(text)) => (name, STANDARD.encode(text).into()),
                    ("SearchStringBase64", item @ Value::String(_)) if !plain => {
                        ("SearchString".into(), item)
                    }
                    (_, item) => (name, item),
                }
            };
            Value::Object(members.into_iter().map(adapt).collect())
        }
        value => value,
    }
}

/// The settings of a web ACL in the order that WAF keeps.
fn settings(properties: Option<Map<String, Value>>) -> Value {
    let mut input = as_input("", Value::Object(properties.unwrap_or_default()));
    if let Some(Value::Array(rules)) = input.get_mut("Rules") {
        let priority = |rule: &Value| rule["Priority"].as_f64().unwrap_or_default();
        rules.sort_by(|a, b| {
            let order = priority(a).partial_cmp(&priority(b));
            order.unwrap_or(Ordering::Equal)
        });
    }
    input
}

/// The name of a setting that is not as wanted. WAF adds its defaults to the settings
/// that it gets. So a setting that `wanted` leaves out only differs if it is still the
/// one of `other`.
fn differs(name: &str, present: &Value, wanted: &Value, other: &Value) -> Option<String> {
    let here = || Some(name.to_owned());
    match wanted {
        Value::Object(members) => {
            if !present.is_object() {
                return here();
            }
            let changed = members
                .iter()
                .find_map(|(name, value)| differs(name, &present[name], value, &other[name]));
            let mut left = other
                .as_object()
                .into_iter()
                .flatten()
                .filter(|(name, value)| {
                    !members.contains_key(*name)
                        && differs(name, &present[name], value, &Value::Null).is_none()
                });
            changed.or_else(|| left.next().map(|(name, _)| name.clone()))
        }
        Value::Array(items) => {
            let has = present.as_array().map_or(&[][..], Vec::as_slice);
            if has.len() != items.len() {
                return here();
            }
            let mut pairs = has.iter().zip(items).enumerate();
            pairs.find_map(|(at, (has, wanted))| differs(name, has, wanted, &other[at]))
        }
        Value::Number(wanted) if present.as_f64() == Number::as_f64(wanted) => None,
        wanted if present == wanted => None,
        _ => here(),
    }
}

/// The ARNs of the IP sets, pattern sets and rule groups that the rules of a web ACL
/// name, also inside of other statements. AWS asks for the permission to change the web
/// ACL on each of them, too.
fn used_by(rules: &Value, arns: &mut BTreeSet<String>) {
    match rules {
        Value::Array(items) => items.iter().for_each(|one| used_by(one, arns)),
        Value::Object(members) => {
            if let Some(Value::String(arn)) = members.get("ARN") {
                arns.insert(arn.clone());
            }
            members.values().for_each(|one| used_by(one, arns));
        }
        _ => {}
    }
}

#[derive(Default, Deserialize)]
struct Stated {
    #[serde(rename = "WebACLArn")]
    arn: Option<String>,
    #[serde(rename = "Settings")]
    settings: Option<Map<String, Value>>,
    #[serde(rename = "Before")]
    before: Option<Map<String, Value>>,
}

impl Stated {
    fn parse(properties: &str) -> Option<Self> {
        match properties {
            "" => Some(Self::default()),
            text => serde_json::from_str(text).ok(),
        }
    }
}

impl Channel {
    pub(super) fn web_acl_settings(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        _physical: &mut String,
    ) -> Result<Attributes> {
        let invalid = || {
            let kind = "invalid settings of a web ACL";
            new_fault(CHANGES, "ResourceProperties", kind)
        };
        let stated = serde_json::from_str(&request.properties).ok();
        let stated: Stated = stated.with_context(invalid)?;
        let earlier = Stated::parse(&request.old).with_context(invalid)?;
        let (status, _) = self
            .asks(ctx, region, request)
            .map_err(|error| about(CHANGES, "StackId", error))?;
        let (wanted, other) = match (request.deletes(), status.contains("ROLLBACK")) {
            (true, false) => return Ok(Attributes::new()), // The web ACL ends too.
            (true, true) => (stated.before, stated.settings),
            _ if request.updates() => (stated.settings, earlier.settings),
            _ => (stated.settings, stated.before),
        };
        let (wanted, other) = (settings(wanted), settings(other));
        let arn = stated.arn.unwrap_or_default();
        let Some(acl) = Acl::parse(region, &arn) else {
            let kind = "it is not the ARN of a web ACL in this Region";
            bail!(new_fault(CHANGES, FIELD, kind));
        };
        let logical = &request.logical;
        let logical = logical
            .strip_suffix(WEB_ACL_SETTINGS_SUFFIX)
            .unwrap_or(logical);
        self.owns(ctx, region, request, logical, WEB_ACL, &acl.reference())
            .map_err(|error| about(CHANGES, FIELD, error))?;
        let read = || -> Result<(Value, String)> {
            let fields = Value::Object(acl.fields());
            let answer = self.waf(ctx, region, READS, &fields)?;
            let token = answer["LockToken"].as_str().unwrap_or_default();
            if !answer["WebACL"].is_object() || token.is_empty() {
                bail!(new_fault(READS, "", INCOMPLETE));
            }
            Ok((answer["WebACL"].clone(), token.to_owned()))
        };
        let (present, token) = read()?;
        if differs("", &present, &wanted, &other).is_none() {
            return Ok(Attributes::new()); // The rollback of a refused change needs no permission.
        }
        let action = |arn: &str| StackAction::new("wafv2:UpdateWebACL", arn);
        self.allow(ctx, region, request, FIELD, action(&arn))?;
        let mut used = BTreeSet::new();
        used_by(&wanted["Rules"], &mut used);
        let used = used.iter().map(|arn| action(arn)).collect::<Vec<_>>();
        self.allow_all(ctx, region, request, "Settings", &used)?;
        let mut input = wanted.as_object().cloned().unwrap_or_default();
        input.extend(acl.fields());
        input.insert("LockToken".into(), token.into());
        self.waf(ctx, region, CHANGES, &Value::Object(input))?;
        if request.deletes() {
            return Ok(Attributes::new());
        }
        // The emulator accepts names that it does not know, and drops them. It also does
        // so when it creates a web ACL.
        let (present, _) = read()?;
        if let Some(lost) = differs("", &present, &wanted, &Value::Null) {
            let kind = format!("the AWS Emulator does not keep {lost}");
            bail!(new_fault(CHANGES, "Settings", Word::received(kind)));
        }
        Ok(Attributes::new())
    }

    pub(super) fn waf(
        &self,
        ctx: &Ctx,
        region: &str,
        operation: &str,
        input: &Value,
    ) -> Result<Value> {
        let target = format!("AWSWAF_20190729.{operation}");
        let media = "application/x-amz-json-1.1";
        self.emulator
            .json(ctx, region, "wafv2", media, &target, input)
    }

    /// Reads the ID of a WAF resource from its reference.
    pub(super) fn waf_id(
        &self,
        _ctx: &Ctx,
        _region: &str,
        request: &CustomRequest,
        physical: &mut String,
    ) -> Result<Attributes> {
        if request.deletes() {
            return Ok(Attributes::new());
        }
        let wanted: Value = serde_json::from_str(&request.properties).unwrap_or_default();
        let reference = wanted["Reference"].as_str().unwrap_or_default();
        let Some(parts) = REFERENCE.captures(reference) else {
            let kind = "invalid reference to a WAF resource";
            bail!(new_fault(ANSWERS, "Reference", kind));
        };
        *physical = parts[1].into();
        Ok(Attributes::from_iter([("Id".into(), json!(&parts[1]))]))
    }
}

#[test]
fn settings_differ_only_if_a_change_is_missing() {
    let stated = |text: &str| settings(serde_json::from_str(text).unwrap());
    let wanted = stated(
        r#"{"Rules": [{"Name": "b", "Priority": "2", "Statement": {"ByteMatchStatement": {"SearchString": "x"}}},
            {"Name": "a", "Priority": "1", "Statement": {"IPSetReferenceStatement": {"Arn": "arn:set"}}}],
            "VisibilityConfig": {"SampledRequestsEnabled": "TRUE", "MetricName": "1"}}"#,
    );
    let as_kept = json!({"Rules": [
        {"Name": "a", "Priority": 1.0, "Statement": {"IPSetReferenceStatement": {"ARN": "arn:set"}}, "Added": 1},
        {"Name": "b", "Priority": 2, "Statement": {"ByteMatchStatement": {"SearchString": "eA=="}}}],
        "VisibilityConfig": {"SampledRequestsEnabled": true, "MetricName": "1"}, "Capacity": 3});
    assert_eq!(differs("", &as_kept, &wanted, &Value::Null), None);
    // A setting that the template gave up is still there.
    let other = json!({"Capacity": 3});
    assert_eq!(
        differs("", &as_kept, &wanted, &other).as_deref(),
        Some("Capacity")
    );
    let other = stated(r#"{"VisibilityConfig": {"MetricName": "2"}}"#);
    assert_eq!(
        differs("", &as_kept, &other, &Value::Null).as_deref(),
        Some("MetricName")
    );
    let mut used = BTreeSet::new();
    used_by(&wanted["Rules"], &mut used);
    assert_eq!(Vec::from_iter(used), ["arn:set"]);
}
