use super::*;
use std::collections::BTreeMap;

fn allowed(op: &str) -> Result<&'static [&'static str]> {
    Ok(match op {
        "CreateTopic" => &["Name"],
        "ListTopics" => &["NextToken"],
        "DeleteTopic" => &["TopicArn"],
        "GetTopicAttributes" => &["TopicArn"],
        "SetTopicAttributes" => &["TopicArn", "AttributeName", "AttributeValue"],
        "Subscribe" => &["TopicArn", "Protocol", "Endpoint", "ReturnSubscriptionArn"],
        "GetSubscriptionAttributes" => &["SubscriptionArn"],
        "Unsubscribe" => &["SubscriptionArn"],
        "ListSubscriptions" => &["NextToken"],
        "ListSubscriptionsByTopic" => &["TopicArn", "NextToken"],
        "Publish" => &["TopicArn", "Message", "Subject"],
        _ => {
            return Err(Error(
                "InvalidAction",
                format!("This SNS operation is not implemented: {op}"),
            ));
        }
    })
}
pub(super) struct Form(BTreeMap<String, String>, std::collections::BTreeSet<String>);
impl Form {
    pub fn value(&self, key: &str) -> &str {
        self.0.get(key).map_or("", String::as_str)
    }
    pub fn valid(&self, key: &str) -> bool {
        !self.1.contains(key)
    }
    pub fn subscription(&self) -> Result<()> {
        if self
            .0
            .get("ReturnSubscriptionArn")
            .is_some_and(|s| !matches!(s.as_str(), "true" | "false"))
        {
            return Err(validation("ReturnSubscriptionArn must be true or false."));
        }
        Ok(())
    }
    pub fn attributes(&self) -> Result<(String, bool)> {
        let mut values: BTreeMap<&str, (Option<&str>, Option<&str>, bool)> = BTreeMap::new();
        let malformed = || invalid("Malformed or duplicate topic attribute field.");
        for (k, v) in &self.0 {
            let Some(s) = k.strip_prefix("Attributes.entry.") else {
                continue;
            };
            let (index, part) = s.split_once('.').ok_or_else(malformed)?;
            if index.is_empty()
                || index.starts_with('0')
                || !index.bytes().all(|c| c.is_ascii_digit())
            {
                return Err(malformed());
            }
            let entry = values.entry(index).or_default();
            match part {
                "key" => entry.0 = Some(v),
                "value" => {
                    entry.1 = Some(v);
                    entry.2 = self.valid(k)
                }
                _ => return Err(malformed()),
            }
        }
        let mut attrs = BTreeMap::new();
        for (key, value, valid) in values.into_values() {
            let (Some(key), Some(value)) = (key, value) else {
                return Err(invalid("Attributes entries require paired key and value."));
            };
            if attrs.insert(key, (value, valid)).is_some() {
                return Err(invalid(&format!("Duplicate topic attribute: {key}")));
            }
        }
        let mut display = String::new();
        let mut fifo = false;
        for (k, (v, valid)) in attrs {
            match k {
                "DisplayName" => {
                    if !valid || !rules::valid_text(v) || v.chars().count() > 100 {
                        return Err(validation(
                            "DisplayName requires at most 100 UTF-8 characters without unsupported XML controls.",
                        ));
                    }
                    display = v.into()
                }
                "FifoTopic" => {
                    fifo = match v {
                        "true" => true,
                        "false" => false,
                        _ => return Err(validation("FifoTopic must be true or false.")),
                    }
                }
                _ => return Err(invalid(&format!("Unsupported topic attribute: {k}"))),
            }
        }
        Ok((display, fifo))
    }
    pub fn endpoint(&self, protocol: &str, region: &str) -> Result<&str> {
        let endpoint = self.value("Endpoint");
        match protocol {
            "sqs" => {
                if !endpoint
                    .strip_prefix(&format!("arn:aws:sqs:{region}:000000000000:"))
                    .is_some_and(|s| !s.is_empty() && !s.contains(':'))
                {
                    return Err(invalid(&format!(
                        "SQS endpoints must be a queue ARN in this region: arn:aws:sqs:{region}:000000000000:<queue>."
                    )));
                }
            }
            "http" | "https" | "email" | "email-json" | "sms" | "lambda" | "application"
            | "firehose" => {}
            _ => {
                return Err(invalid(&format!(
                    "Unsupported subscription protocol: {protocol}"
                )));
            }
        }
        if endpoint.is_empty()
            || endpoint.len() > 2048
            || !self.valid("Endpoint")
            || !rules::valid_text(endpoint)
        {
            return Err(invalid("Endpoint is required and limited to 2048 bytes."));
        }
        if matches!(protocol, "http" | "https")
            && (!web_url(protocol, endpoint) || endpoint.chars().any(char::is_whitespace))
        {
            return Err(invalid(
                "HTTP/S endpoints must be absolute URLs with a hostname and the selected protocol.",
            ));
        }
        if protocol == "lambda" && !endpoint.starts_with("arn:aws:lambda:") {
            return Err(invalid("Lambda endpoints must be Lambda function ARNs."));
        }
        Ok(endpoint)
    }
}
fn web_url(protocol: &str, text: &str) -> bool {
    let Some((scheme, rest)) = text.split_once("://") else {
        return false;
    };
    if !scheme.eq_ignore_ascii_case(protocol) || text.bytes().any(|b| b.is_ascii_control()) {
        return false;
    }
    let rest = rest.split('?').next().unwrap_or_default();
    let (authority, path) = rest.split_once('/').unwrap_or((rest, ""));
    let escapes = |s: &str| {
        s.split('%').skip(1).all(|v| {
            v.as_bytes()
                .get(..2)
                .is_some_and(|v| v.iter().all(u8::is_ascii_hexdigit))
        })
    };
    if !escapes(path) || !escapes(authority) {
        return false;
    }
    let common = |b: u8| b.is_ascii_alphanumeric() || b"-._~!$&'()*+,;=:".contains(&b);
    let (user, authority) = authority.rsplit_once('@').unwrap_or(("", authority));
    let host_byte = |b: u8| common(b) || br#"[]<>""#.contains(&b);
    if authority.is_empty()
        || !user.bytes().all(|b| common(b) || b == b'@' || b == b'%')
        || !authority
            .bytes()
            .all(|b| !b.is_ascii() || host_byte(b) || b == b'%')
    {
        return false;
    }
    let mut zone = false;
    for escape in authority.split('%').skip(1) {
        // The escape check above guarantees two ASCII hex digits.
        let Ok(byte) = u8::from_str_radix(&escape[..2], 16) else {
            return false;
        };
        if byte == b'%' && authority.starts_with('[') {
            zone = true;
        } else if byte != b'%'
            && (if zone {
                byte != b' ' && !host_byte(byte)
            } else {
                byte.is_ascii()
            })
        {
            return false;
        }
    }
    if let Some(addr) = authority.strip_prefix('[') {
        return addr.rsplit_once(']').is_some_and(|(host, port)| {
            !host.is_empty()
                && (port.is_empty()
                    || port
                        .strip_prefix(':')
                        .is_some_and(|s| s.bytes().all(|b| b.is_ascii_digit())))
        });
    }
    authority
        .rsplit_once(':')
        .is_none_or(|(host, port)| !host.is_empty() && port.bytes().all(|b| b.is_ascii_digit()))
}
pub(super) fn parse(r: &Input) -> Result<(&str, Form)> {
    if r.method() != "POST"
        || r.uri().path() != "/"
        || r.uri().query().is_some_and(|s| !s.is_empty())
    {
        return Err(validation(
            "Use the regional root POST endpoint without query parameters.",
        ));
    }
    if !field(r, "x-amz-target").is_empty() {
        return Err(validation("SNS uses Query/XML, not JSON target dispatch."));
    }
    if !field(r, "x-amz-security-token").is_empty() {
        return Err(denied("Session tokens are not supported."));
    }
    let region = field(r, "x-simulator-region");
    let auth = field(r, "authorization");
    let region = if !auth.is_empty() {
        let parts: Vec<_> = auth
            .split_once("Credential=")
            .and_then(|(_, v)| v.split(',').next())
            .unwrap_or_default()
            .split('/')
            .take(6)
            .collect();
        if parts.len() != 5
            || !parts[0].starts_with("TCSIM")
            || parts[1].is_empty()
            || parts[3] != "sns"
            || parts[4] != "aws4_request"
        {
            return Err(denied(
                "Use unsigned requests or dummy TCSIM credentials with an SNS signing scope.",
            ));
        }
        if !region.is_empty() && parts[2] != region {
            return Err(validation("Region header and credential scope disagree."));
        }
        parts[2]
    } else if region.is_empty() {
        "us-east-1"
    } else {
        region
    };
    if !tenka_sim_rules::aws::REGIONS.contains(&region) {
        return Err(validation("Unsupported simulator region."));
    }
    let data = r.body();
    if data.len() > rules::LIMIT {
        return Err(Error(
            "RequestEntityTooLarge",
            "SNS Query requests are limited to 1 MiB.".into(),
        ));
    }
    if !crate::shared::query::valid_form(data) {
        return Err(validation("Malformed SNS Query body."));
    }
    let mut fields = BTreeMap::new();
    let mut bad = std::collections::BTreeSet::new();
    for pair in data.split(|b| *b == b'&').filter(|p| !p.is_empty()) {
        let Some((k, v)) = form_urlencoded::parse(pair).next() else {
            continue;
        };
        if let Some(pos) = pair.iter().position(|b| *b == b'=')
            && percent_encoding::percent_decode(&pair[pos + 1..])
                .decode_utf8()
                .is_err()
        {
            bad.insert(k.to_string());
        }
        if fields.insert(k.into_owned(), v.into_owned()).is_some() {
            return Err(validation("Duplicate SNS Query fields are unsupported."));
        }
    }
    let q = Form(fields, bad);
    if q.value("Version") != "2010-03-31" {
        return Err(validation("Use SNS Version 2010-03-31."));
    }
    let op = q.value("Action");
    let keys = allowed(op)?;
    let mut attrs = false;
    for k in q.0.keys() {
        if k.starts_with("Attributes.entry.") {
            attrs = true;
            continue;
        }
        if !matches!(k.as_str(), "Action" | "Version") && !keys.contains(&k.as_str()) {
            return Err(validation(&format!("Unsupported request field: {k}")));
        }
    }
    if attrs && op != "CreateTopic" {
        return Err(validation(
            "Attributes are only supported for CreateTopic in this subset.",
        ));
    }
    Ok((region, q))
}

#[cfg(test)]
mod url_tests {
    use super::web_url;

    #[test]
    fn validate_escapes_by_component() {
        for url in [
            "http://127.0.0.1?msg=/%zz",
            "http://[::1%25lo]:80/%20",
            "http://local/%FF",
        ] {
            assert!(web_url("http", url), "{url}");
        }
        for url in [
            "http://127.0.0.1%zz/notifications",
            "http://127.0.0.1^/",
            "http://local/%zz",
            "http://local%41/",
            "http://u%zz@local/",
        ] {
            assert!(!web_url("http", url), "{url}");
        }
    }
}
