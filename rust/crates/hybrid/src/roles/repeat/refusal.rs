//! What the emulator misses in the policies of a role.
use crate::{
    Reply,
    provision::json,
    sign::header,
    stacks::{text_at, xml},
};
use regex::bytes::Regex;
use std::sync::LazyLock;

/// The part of an answer that can tell a refusal.
const START: usize = 64 << 10;

/// The resource is empty if the refusal names none.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Need {
    pub action: String,
    pub resource: String,
}

impl Need {
    /// The resource as a policy names it.
    pub fn named(&self) -> &str {
        if self.resource.is_empty() {
            "*"
        } else {
            &self.resource
        }
    }

    pub fn is_any(&self, actions: &[&str]) -> bool {
        actions.contains(&self.action.as_str())
    }
}

static MISSING: LazyLock<Regex> = LazyLock::new(|| {
    const ACTION: &str = "[a-z0-9-]{1,64}:[A-Za-z0-9]{1,128}";
    const RESOURCE: &str =
        r#"\*|arn:aws:[a-z0-9-]+:[a-z0-9-]*:[0-9]*:(?:[^\t\n\x0c\r "<>&*?$\\]+(?:[:/]\*)?|\*)"#;
    let text = format!(
        r"(?-u)User: ([^\t\n\x0c\r ]+) is not authorized to perform: ({ACTION})(?: on resource: ({RESOURCE}))? because no identity-based policy allows the ({ACTION}) action"
    );
    Regex::new(&text).expect("a valid pattern")
});

/// The code of an error as an SDK reads it: from the header, a JSON object or an XML
/// document.
fn code(answer: &Reply, body: &[u8]) -> String {
    let stated = header(answer.headers(), "x-amzn-errortype").to_owned();
    let read = |json: json::Json| {
        let texts = (json.text_field("__type"), json.text_field("code"));
        let whole = texts.0.is_some() && texts.1.is_some();
        let named = [texts.0, texts.1].into_iter().flatten();
        (whole, named.collect::<Vec<_>>())
    };
    let (whole, mut named) =
        json::parse(body).map_or_else(Default::default, |text| read(text.json));
    if !whole {
        named.extend(xml(body, |root| text_at(root, "Error>Code")).ok());
    }
    // Some have a namespace before the code or a URL after it.
    let mut all = std::iter::once(stated).chain(named);
    let code = all.find(|code| !code.is_empty()).unwrap_or_default();
    let code = code.split(':').next().unwrap_or_default();
    code.rsplit('#').next().unwrap_or_default().into()
}

/// The permission that an answer misses, and who does not have it.
pub fn missing(answer: &Reply) -> Option<(Need, String)> {
    if ![400, 403].contains(&answer.status().as_u16()) {
        return None;
    }
    let start = &answer.body()[..answer.body().len().min(START)];
    let found = MISSING.captures(start)?;
    let text = |i| {
        let bytes = found.get(i).map_or(&b""[..], |part| part.as_bytes());
        String::from_utf8(bytes.into()).ok()
    };
    let (who, action, resource) = (text(1)?, text(2)?, text(3)?);
    // An error with another code can quote the refusal of a later request.
    let refused = ["AccessDenied", "AccessDeniedException"].contains(&code(answer, start).as_str());
    (refused && action == text(4)?).then_some((Need { action, resource }, who))
}

#[test]
fn only_a_refusal_for_a_missing_permission_counts() {
    let text = |on: &str, action: &str| {
        format!(
            "User: arn:aws:sts::1:assumed-role/r/s is not authorized to perform: logs:PutLogEvents{on} because no identity-based policy allows the {action} action"
        )
    };
    let reply = |status: u16, body: String| {
        let mut reply = Reply::new(body.into_bytes());
        *reply.status_mut() = http::StatusCode::from_u16(status).unwrap();
        reply
    };
    let group = " on resource: arn:aws:logs:us-east-1:1:log-group:g:*";
    let good = text(group, "logs:PutLogEvents");
    let json = |kind: &str| format!(r#"{{"__type":"{kind}","message":"{good}"}}"#);
    let resource = |reply: &Reply| missing(reply).map(|(need, _)| need.resource);
    let whole = Some("arn:aws:logs:us-east-1:1:log-group:g:*".to_owned());
    assert_eq!(
        resource(&reply(400, json("x#AccessDeniedException:u"))),
        whole
    );
    let xml = format!("<R><Error><Code>AccessDenied</Code><Message>{good}</Message></Error></R>");
    assert_eq!(resource(&reply(403, xml)), whole);
    for other in [
        reply(200, json("AccessDeniedException")),
        reply(400, json("ValidationException")),
        reply(
            400,
            json("AccessDeniedException").replace("the logs", "the sqs"),
        ),
        reply(400, json("AccessDeniedException").replace(":g:", ":g?:")),
    ] {
        assert_eq!(missing(&other), None);
    }
    let bare = format!(
        r#"{{"code":"AccessDenied","message":"{}"}}"#,
        text("", "logs:PutLogEvents")
    );
    let (need, who) = missing(&reply(400, bare)).unwrap();
    assert_eq!(
        (need.named(), who.as_str()),
        ("*", "arn:aws:sts::1:assumed-role/r/s")
    );
}
