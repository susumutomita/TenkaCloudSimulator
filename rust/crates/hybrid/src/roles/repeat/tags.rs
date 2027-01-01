//! What a request states that conditions are about: its tags, and a few members.
use super::{
    Asked,
    members::{Members, hides_form, only_members, read, text, texts},
};
use crate::{
    form::Form,
    provision::{
        Tags,
        json::{Json, folded},
    },
    roles::{
        conditions::view::{REQUEST_TAG, TAG_KEYS, View},
        context::Entry,
    },
};
use http::Method;
use std::collections::BTreeMap;

/// How a member of a request states tags.
#[derive(Clone, Copy)]
enum Shape {
    /// Objects with these two members.
    Pairs(&'static str, &'static str),
    Map,
    /// The keys of tags that the request removes.
    Keys,
}
use Shape::{Keys, Map, Pairs};

/// The requests whose tags Tenka reads, by the service and the operation. The forms are
/// those of the API models of AWS.
fn form_of(service: &str, operation: &str) -> Option<(&'static str, Shape)> {
    Some(match (service, operation) {
        ("bedrock", "CreateGuardrail" | "CreateInferenceProfile" | "TagResource") => {
            ("tags", Pairs("key", "value"))
        }
        ("bedrock", "UntagResource") => ("tagKeys", Keys),
        ("cognito-idp", "CreateUserPool" | "UpdateUserPool") => ("UserPoolTags", Map),
        ("cognito-idp", "TagResource") => ("Tags", Map),
        ("cognito-idp", "UntagResource") => ("TagKeys", Keys),
        ("dynamodb", "CreateTable" | "TagResource") => ("Tags", Pairs("Key", "Value")),
        ("dynamodb", "UntagResource") => ("TagKeys", Keys),
        ("events", "PutRule" | "TagResource") => ("Tags", Pairs("Key", "Value")),
        ("events", "UntagResource") => ("TagKeys", Keys),
        ("kms", "CreateKey" | "TagResource") => ("Tags", Pairs("TagKey", "TagValue")),
        ("kms", "UntagResource") => ("TagKeys", Keys),
        ("lambda", "CreateFunction" | "TagResource") => ("Tags", Map),
        ("logs", "CreateLogGroup" | "TagLogGroup" | "TagResource") => ("tags", Map),
        ("logs", "UntagLogGroup") => ("tags", Keys),
        ("logs", "UntagResource") => ("tagKeys", Keys),
        ("secretsmanager", "CreateSecret" | "TagResource") => ("Tags", Pairs("Key", "Value")),
        ("secretsmanager", "UntagResource") => ("TagKeys", Keys),
        ("ssm", "AddTagsToResource" | "PutParameter") => ("Tags", Pairs("Key", "Value")),
        ("ssm", "RemoveTagsFromResource") => ("TagKeys", Keys),
        ("states", "CreateActivity" | "CreateStateMachine" | "TagResource") => {
            ("tags", Pairs("key", "value"))
        }
        ("states", "UntagResource") => ("tagKeys", Keys),
        _ => return None,
    })
}

/// The operations of `form_of` that a path names. The last part of a path that ends
/// with a slash is the resource.
const PATHS: [(&str, &str, &str); 6] = [
    ("bedrock", "/guardrails", "CreateGuardrail"),
    ("bedrock", "/inference-profiles", "CreateInferenceProfile"),
    ("bedrock", "/tagResource", "TagResource"),
    ("bedrock", "/untagResource", "UntagResource"),
    ("lambda", "/2015-03-31/functions", "CreateFunction"),
    ("lambda", "/2017-03-31/tags/", "TagResource"),
];

/// The operation that the path or a header of a request names.
fn operation<'a>(asked: &Asked<'a>) -> Option<&'a str> {
    let service = asked.service();
    if !["bedrock", "lambda"].contains(&service) {
        let mut targets = asked.request.headers().get_all("x-amz-target").iter();
        let target = targets.next().filter(|_| targets.next().is_none())?;
        return target.to_str().ok()?.rsplit('.').next();
    }
    let path = asked.request.uri().path();
    let named = |path: &str| {
        let found = PATHS
            .iter()
            .find(|(owner, known, _)| *owner == service && *known == path);
        found.map(|(_, _, operation)| *operation)
    };
    let parent = || path.rfind('/').map(|end| &path[..=end]);
    let known = named(path).or_else(|| named(parent()?));
    known.filter(|_| asked.request.method() == Method::POST)
}

fn about(name: &str) -> bool {
    name.to_lowercase().contains("tag")
}

/// Whether a member at any depth is about tags. Of two with the same name, the last one
/// counts.
fn mentions(json: &Json) -> bool {
    match json {
        Json::Array(items) => items.iter().any(mentions),
        Json::Object(members) => {
            let last: BTreeMap<_, _> = members.iter().map(|(name, value)| (name, value)).collect();
            last.into_iter()
                .any(|(name, value)| about(name) || mentions(value))
        }
        _ => false,
    }
}

/// The tags that a request states.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Sent {
    pub set: Tags,
    /// The keys of tags that the request removes.
    pub removed: Vec<String>,
}

impl Sent {
    pub fn add_to(&self, view: &View) -> View {
        let mut view = view.with_tags(REQUEST_TAG, &self.set);
        if !self.removed.is_empty() {
            let keys = Entry::list(self.removed.clone());
            view.entries.insert(TAG_KEYS.into(), keys);
        }
        view
    }

    /// Reads the tags of a request. Each operation states them in one place. They are
    /// unknown if anything else in the request is about tags.
    pub fn read(asked: &Asked<'_>) -> Self {
        let query = asked.query();
        let mut headers = asked.request.headers().keys();
        if about(query) || query.contains('%') || headers.any(|name| about(name.as_str())) {
            return Self::default();
        }
        let form = operation(asked).and_then(|name| form_of(asked.service(), name));
        Self::of(asked.body, form).unwrap_or_default()
    }

    fn of(body: &[u8], form: Option<(&str, Shape)>) -> Option<Self> {
        let mut sent = Self::default();
        sent.set.complete = true;
        if body.is_empty() {
            return Some(sent);
        }
        let json = read(body)?;
        let members = only_members(&json)?;
        if hides_form(body, about) {
            return None;
        }
        for (name, value) in members {
            match form.filter(|(member, _)| *member == name) {
                Some((_, Keys)) => {
                    sent.removed = texts(value)?.into_iter().map(str::to_owned).collect();
                }
                Some((_, shape)) => sent.set.values = values(shape, value)?,
                None if about(name) || mentions(value) => return None,
                None => {}
            }
        }
        Some(sent)
    }
}

fn values(shape: Shape, json: &Json) -> Option<BTreeMap<String, String>> {
    let mut members = Members::new();
    match (shape, json) {
        (Pairs(key, value), Json::Array(items)) => {
            for item in items {
                let tag = only_members(item).filter(|tag| tag.len() == 2)?;
                let (name, value) = (text(tag.get(key)?)?, tag.get(value)?);
                if members.insert(name, value).is_some() {
                    return None;
                }
            }
        }
        (Map, object) => members = only_members(object)?,
        _ => return None,
    }
    let pair = |(name, value): (&str, &Json)| {
        (!name.is_empty()).then(|| Some((name.to_owned(), text(value)?.to_owned())))?
    };
    members.into_iter().map(pair).collect()
}

/// The condition keys whose value a request states in one member.
const STATED: [(&str, &str, &str, &str); 1] = [(
    "monitoring",
    "PutMetricData",
    "cloudwatch:namespace",
    "Namespace",
)];

/// Adds the condition key that a request states in a member. The key stays unknown if
/// two readers of the request could find different values.
pub fn with_member(asked: &Asked<'_>, view: View) -> View {
    let Some((key, value)) = stated(asked) else {
        return view;
    };
    let mut view = view;
    view.entries.insert(key.into(), Entry::text(value));
    view
}

fn stated(asked: &Asked<'_>) -> Option<(&'static str, String)> {
    let known = |operation: &str| {
        let mut rows = STATED.iter();
        rows.find(|(service, name, ..)| *service == asked.service() && *name == operation)
    };
    let body = asked.body;
    let mut members = BTreeMap::new();
    let (_, _, key, member) = if let Some(operation) = operation(asked) {
        let row = known(operation)?;
        let json = read(body)?;
        let fields = only_members(&json)?;
        if hides_form(body, |name| name == "Action" || folded(name, row.3)) {
            return None;
        }
        for (name, value) in fields {
            members.insert(name.to_owned(), text(value).unwrap_or_default().to_owned());
        }
        row
    } else {
        // AWS Query names the operation in the form. A client encodes the characters of
        // JSON and CBOR in it.
        let plain = |byte: &u8| byte.is_ascii_graphic() && !b"\"{".contains(byte);
        let body = std::str::from_utf8(body).ok()?;
        let form = Form::parse(body).filter(|_| body.as_bytes().iter().all(plain))?;
        for (name, values) in form.iter() {
            let value = values.first().filter(|_| values.len() == 1);
            members.insert(name.to_owned(), value.cloned().unwrap_or_default());
        }
        known(members.get("Action")?)?
    };
    let other = |name: &String| name != member && folded(name, member);
    let value = members.get(*member).filter(|value| !value.is_empty())?;
    let clear = asked.query().is_empty() && !members.keys().any(other);
    clear.then(|| (*key, value.clone()))
}

#[test]
fn a_request_states_its_tags_in_one_place() {
    let of = |body: &str, service, operation| {
        let sent = Sent::of(body.as_bytes(), form_of(service, operation))?;
        let values = sent.set.values.into_iter().map(|(k, v)| format!("{k}={v}"));
        Some(values.chain(sent.removed).collect::<Vec<_>>().join(","))
    };
    let some = |text: &str| Some(text.to_owned());
    let pairs = r#"{"Name":"n","Tags":[{"Key":"a","Value":"1"},{"Value":"","Key":"b"}]}"#;
    assert_eq!(of(pairs, "ssm", "PutParameter"), some("a=1,b="));
    assert_eq!(of(pairs, "ssm", "GetParameter"), None);
    assert_eq!(
        of(r#"{"tags":{"a":"1"}}"#, "logs", "TagResource"),
        some("a=1")
    );
    assert_eq!(
        of(r#"{"tagKeys":["a","b"]}"#, "logs", "UntagResource"),
        some("a,b")
    );
    assert_eq!(of("", "logs", "x"), some(""));
    assert_eq!(of(r#"{"a":{"b":[1]}}"#, "logs", "x"), some(""));
    for other in [
        r#"{"tags":{"a":"1","a":"2"}}"#,
        r#"{"tags":{"a":1}}"#,
        r#"{"tags":{"":"1"}}"#,
        r#"{"tags":{"a":"1"},"Tags":{}}"#,
        r#"{"tags":{"a":"1"},"x":"&tags=1"}"#,
        r#"{"tags":{"a":"1"},"x":{"myTag":1}}"#,
        r#"{"tags":null}"#,
        r#"{"tags":{"a":"\ud800"}}"#,
    ] {
        assert_eq!(of(other, "logs", "TagResource"), None, "{other}");
    }
}
