//! SNS Query admission and IAM policy decisions for local publishers.
use alloc::{collections::BTreeSet, string::String, vec::Vec};
use serde::Deserialize;
pub const LIMIT: usize = 1 << 20;
pub fn selected(service: &str, auth: &str) -> bool {
    service == "sns" || service.is_empty() && auth.contains("/sns/aws4_request")
}
pub fn valid_text(s: &str) -> bool {
    s.chars()
        .all(|c| c >= ' ' && !matches!(c, '\u{fffe}' | '\u{ffff}'))
}
pub fn topic(name: &str, fifo: bool) -> bool {
    let Some(base) = (if fifo {
        name.strip_suffix(".fifo")
    } else {
        Some(name)
    }) else {
        return false;
    };
    !base.is_empty()
        && name.len() <= 256
        && base
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-'))
}
pub fn region(arn: &str) -> Option<&str> {
    let mut parts = arn.strip_prefix("arn:aws:sns:")?.split(':');
    let region = parts.next()?;
    if parts.next()? != "000000000000" {
        return None;
    }
    let name = parts.next()?;
    (parts.next().is_none() && topic(name, name.ends_with(".fifo"))).then_some(region)
}
pub fn subscription(arn: &str) -> Option<(&str, &str)> {
    if arn.len() > 512 {
        return None;
    }
    let (topic, id) = arn.rsplit_once(':')?;
    let r = region(topic)?;
    let (prefix, number) = r.rsplit_once('-')?;
    let (country, rest) = prefix.split_once('-')?;
    if country.len() != 2
        || !country.bytes().all(|c| c.is_ascii_lowercase())
        || number.is_empty()
        || !number.bytes().all(|c| c.is_ascii_digit())
        || rest.split('-').any(|s| {
            s.is_empty()
                || !s
                    .bytes()
                    .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit())
        })
    {
        return None;
    }
    let lengths: Vec<_> = id.split('-').map(str::len).collect();
    if !(lengths == [32] || lengths == [8, 4, 4, 4, 12])
        || !id.bytes().all(|b| b == b'-' || b.is_ascii_hexdigit())
    {
        return None;
    }
    Some((topic, r))
}
pub fn subject(s: &str) -> bool {
    s.chars().count() < 100
        && !s
            .chars()
            .any(|c| c.is_control() || matches!(c, '\u{2028}' | '\u{2029}'))
}

#[derive(Deserialize)]
#[serde(untagged)]
enum One {
    Text(String),
    Single([String; 1]),
}
impl One {
    fn text(&self) -> &str {
        match self {
            Self::Text(t) | Self::Single([t]) => t,
        }
    }
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields, rename_all = "PascalCase")]
struct Principal {
    service: One,
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields, rename_all = "PascalCase")]
struct Condition {
    string_equals_if_exists: alloc::collections::BTreeMap<String, One>,
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields, rename_all = "PascalCase")]
struct Statement {
    sid: Option<String>,
    effect: String,
    principal: Principal,
    action: One,
    resource: One,
    condition: Option<Condition>,
}
#[derive(Deserialize)]
#[serde(untagged)]
enum Statements {
    One(alloc::boxed::Box<Statement>),
    Many(Vec<Statement>),
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields, rename_all = "PascalCase")]
pub struct Policy {
    version: String,
    id: Option<String>,
    statement: Statements,
}
pub const NOTIFICATIONS: &str = "codestar-notifications.amazonaws.com";
const SERVICES: [&str; 4] = [
    NOTIFICATIONS,
    "social-messaging.amazonaws.com",
    "sms-voice.amazonaws.com",
    "ssm-incidents.amazonaws.com",
];
fn valid_id(id: Option<&str>) -> bool {
    id.is_none_or(|s| (1..=128).contains(&s.len()) && s.chars().all(crate::policy::is_printable))
}
impl Policy {
    pub fn allows(&self, arn: &str, publisher: &str) -> Option<bool> {
        if !matches!(self.version.as_str(), "2008-10-17" | "2012-10-17")
            || !valid_id(self.id.as_deref())
        {
            return None;
        }
        let items: &[Statement] = match &self.statement {
            Statements::One(s) => core::slice::from_ref(s.as_ref()),
            Statements::Many(v) => v,
        };
        if !(1..=8).contains(&items.len()) {
            return None;
        }
        let mut seen = BTreeSet::new();
        let (mut grant, mut deny) = (false, false);
        for s in items {
            let service = s.principal.service.text();
            if !valid_id(s.sid.as_deref())
                || s.sid.as_ref().is_some_and(|id| !seen.insert(id))
                || !SERVICES.contains(&service)
                || !s.action.text().eq_ignore_ascii_case("SNS:Publish")
                || s.resource.text() != arn
            {
                return None;
            }
            let mut applies = service == publisher;
            if let Some(cond) = &s.condition {
                let map = &cond.string_equals_if_exists;
                let (key, value) = map.first_key_value()?;
                if map.len() != 1
                    || !key.eq_ignore_ascii_case("aws:SourceAccount")
                    || value.text().is_empty()
                {
                    return None;
                }
                applies &= Some(value.text()) == arn.split(':').nth(4);
            }
            match s.effect.as_str() {
                "Allow" => grant |= applies,
                "Deny" => deny |= applies,
                _ => return None,
            }
        }
        Some(grant && !deny)
    }
}
