use alloc::{collections::BTreeMap, format, string::String};
pub const TOO_LARGE: &str = "Query request exceeds 1 MiB.";
pub const LIMIT: usize = 1 << 20;
pub type Form = BTreeMap<String, String>;
#[derive(Debug, PartialEq, Eq)]
pub struct Error(pub &'static str, pub String);
impl Error {
    pub fn validation(text: impl Into<String>) -> Self {
        Self("ValidationError", text.into())
    }
    pub fn denied(text: impl Into<String>) -> Self {
        Self("AccessDenied", text.into())
    }
}
pub type Result<T> = core::result::Result<T, Error>;

pub fn matches(method: &str, mime: &[u8]) -> bool {
    method == "POST" && mime.starts_with(b"application/x-www-form-urlencoded")
}
pub fn region<'a>(
    root: bool,
    header: &'a str,
    auth: &'a str,
    token: bool,
    size: usize,
) -> Result<&'a str> {
    if !root {
        return Err(Error::validation(
            "Use the root CloudFormation Query endpoint.",
        ));
    }
    let mut region = if header.is_empty() {
        "us-east-1"
    } else {
        header
    };
    if !auth.is_empty() {
        let scope = auth.split_once("Credential=").map_or("", |(_, v)| v);
        if !scope.starts_with("TCSIM") {
            return Err(Error::denied(
                "Use unsigned requests or dummy TCSIM credentials.",
            ));
        }
        let mut iter = scope.split('/');
        if let Some(value) = iter.nth(2)
            && iter.next().is_some()
        {
            if !header.is_empty() && header != value {
                return Err(Error::validation("Region scope mismatch."));
            }
            region = value;
        }
    }
    if !crate::aws::REGIONS.contains(&region) || token {
        return Err(Error::validation("Unsupported region or session token."));
    }
    if size > LIMIT {
        return Err(Error::validation(TOO_LARGE));
    }
    Ok(region)
}
pub fn get<'a>(form: &'a Form, name: &str) -> &'a str {
    form.get(name).map_or("", String::as_str)
}
pub fn valid_id(v: &str, number: bool) -> bool {
    v.len() <= 128
        && v.as_bytes()
            .first()
            .is_some_and(|b| b.is_ascii_alphabetic() || number && b.is_ascii_digit())
        && v.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'-')
}

pub fn action(form: &Form, repeated: bool) -> Result<&str> {
    let name = get(form, "Action");
    if !matches!(
        name,
        "CreateStack"
            | "DescribeStacks"
            | "DeleteStack"
            | "DescribeStackEvents"
            | "GetTemplate"
            | "ValidateTemplate"
    ) {
        return Err(Error("NotImplemented","Only CreateStack, DescribeStacks, DescribeStackEvents, GetTemplate, DeleteStack and ValidateTemplate are supported.".into()));
    }
    if get(form, "Version") != "2010-05-15" {
        return Err(Error::validation(
            "Use CloudFormation API version 2010-05-15.",
        ));
    }
    if repeated {
        return Err(Error::validation("Repeated Query fields are unsupported."));
    }
    let create = name == "CreateStack";
    for (key, value) in form {
        if name == "ValidateTemplate" {
            if !matches!(
                key.as_str(),
                "Action" | "Version" | "TemplateBody" | "TemplateURL"
            ) {
                return Err(Error::validation(
                    "ValidateTemplate supports only an inline TemplateBody or a TemplateURL.",
                ));
            }
            continue;
        }
        let mut member = false;
        if key.contains(".member.") {
            let mut parts = key.split('.');
            let list = parts.next().unwrap_or_default();
            let literal = parts.next();
            let idx = parts.next().unwrap_or_default();
            let max = match list {
                "Parameters" => 200,
                "Tags" => 50,
                "Capabilities" => 3,
                _ => 100,
            };
            if idx.starts_with('0')
                || !idx.bytes().all(|b| b.is_ascii_digit())
                || !idx.parse::<u16>().is_ok_and(|n| n > 0 && n <= max)
            {
                return Err(Error::validation("Unsupported member index."));
            }
            if list == "Parameters"
                && (get(form, &format!("Parameters.member.{idx}.ParameterKey")).is_empty()
                    || !form.contains_key(&format!("Parameters.member.{idx}.ParameterValue")))
            {
                return Err(Error::validation(
                    "Parameter members require both key and value.",
                ));
            }
            if list == "Tags"
                && (get(form, &format!("Tags.member.{idx}.Key")).is_empty()
                    || !form.contains_key(&format!("Tags.member.{idx}.Value")))
            {
                return Err(Error::validation("Tag members require both key and value."));
            }
            let field = parts.next();
            member = literal == Some("member")
                && parts.next().is_none()
                && matches!(
                    (name, list, field),
                    (
                        "CreateStack",
                        "Parameters",
                        Some("ParameterKey" | "ParameterValue")
                    ) | ("CreateStack", "Tags", Some("Key" | "Value"))
                        | ("CreateStack", "Capabilities", None)
                        | ("DeleteStack", "RetainResources", None)
                );
        }
        match key.as_str() {
            "Action" | "Version" | "StackName" => {}
            "TemplateBody" | "TemplateURL" => {
                if !create {
                    return Err(Error::validation("CreateStack-only field."));
                }
            }
            "ClientRequestToken" => {
                if name != "DeleteStack" && !create {
                    return Err(Error::validation(
                        "ClientRequestToken is supported only by CreateStack and DeleteStack.",
                    ));
                }
                if !create && !super::events::valid_token(value) {
                    return Err(Error::validation("Invalid ClientRequestToken."));
                }
            }
            "NextToken" => {
                if name != "DescribeStackEvents" {
                    return Err(Error::validation(
                        "NextToken is supported only by DescribeStackEvents.",
                    ));
                }
            }
            "TemplateStage" => {
                if name != "GetTemplate" {
                    return Err(Error::validation(
                        "TemplateStage is supported only by GetTemplate.",
                    ));
                }
            }
            "Parameters" | "Tags" | "Capabilities" if create && value.is_empty() => {}
            _ if member => {}
            _ => return Err(Error::validation(format!("Unsupported Query field: {key}"))),
        }
    }
    if form.contains_key("TemplateBody") && form.contains_key("TemplateURL") {
        return Err(Error::validation(
            "Send an inline TemplateBody or a TemplateURL, not both.",
        ));
    }
    Ok(name)
}

pub struct Creation {
    pub parameters: Form,
    pub tags: Form,
    pub capabilities: String,
}
pub fn creation(form: &Form) -> Result<Creation> {
    if !valid_id(get(form, "StackName"), false) {
        return Err(Error::validation("Use a valid stack name."));
    }
    let mut parameters = Form::new();
    let mut tags = Form::new();
    for (field, k, v, map, limit, duplicate) in [
        (
            "Parameters",
            "ParameterKey",
            "ParameterValue",
            &mut parameters,
            200,
            "Duplicate parameter name.",
        ),
        ("Tags", "Key", "Value", &mut tags, 50, "Duplicate tag key."),
    ] {
        for i in 1..=limit {
            let name = get(form, &format!("{field}.member.{i}.{k}"));
            if !name.is_empty()
                && map
                    .insert(
                        name.into(),
                        get(form, &format!("{field}.member.{i}.{v}")).into(),
                    )
                    .is_some()
            {
                return Err(Error::validation(duplicate));
            }
        }
    }
    let mut capabilities = alloc::vec::Vec::new();
    for i in 1..=3 {
        if let Some(cap) = form.get(&format!("Capabilities.member.{i}")) {
            if !matches!(
                cap.as_str(),
                "CAPABILITY_IAM" | "CAPABILITY_NAMED_IAM" | "CAPABILITY_AUTO_EXPAND"
            ) {
                return Err(Error::validation(
                    "Capabilities are CAPABILITY_IAM, CAPABILITY_NAMED_IAM and CAPABILITY_AUTO_EXPAND.",
                ));
            }
            capabilities.push(cap.as_str());
        }
    }
    Ok(Creation {
        parameters,
        tags,
        capabilities: capabilities.join(" "),
    })
}
