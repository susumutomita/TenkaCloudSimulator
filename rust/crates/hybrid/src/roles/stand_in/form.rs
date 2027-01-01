//! The requests that change a stack, as Tenka reads them.
use crate::{form::Form, provision::json::folded};
use std::collections::{BTreeMap, BTreeSet};

const SWITCHES: [&str; 3] = ["", "true", "false"];

/// They decide what Tenka evaluates.
const PLAIN_FIELDS: [&str; 7] = [
    "Action",
    "ChangeSetName",
    "RoleARN",
    "StackName",
    "TemplateBody",
    "TemplateURL",
    "UsePreviousTemplate",
];

/// A field of one item of a list, such as Tags.member.1 and Key.
fn item(field: &str) -> Option<(&str, &str)> {
    let (item, name) = field.rsplit_once('.')?;
    let (list, number) = item.split_once(".member.")?;
    let known = match list {
        "Parameters" => ["ParameterKey", "ParameterValue", "UsePreviousValue"].contains(&name),
        "Tags" => ["Key", "Value"].contains(&name),
        _ => false,
    };
    let numbered = number.starts_with(|first: char| ('1'..='9').contains(&first))
        && number.bytes().all(|byte| byte.is_ascii_digit());
    (known && numbered).then_some((item, name))
}

/// Whether two readers of a request cannot understand it in different ways. It knows
/// the forms that are clear, and refuses any other.
pub fn reads_one_way(form: &Form) -> bool {
    let mut items = BTreeMap::<&str, BTreeMap<&str, &str>>::new();
    for (field, values) in form.iter() {
        let [value] = values else {
            return false;
        };
        let small = field.to_lowercase();
        if !small.starts_with("parameters") && !small.starts_with("tags") {
            if PLAIN_FIELDS
                .iter()
                .any(|name| field != *name && folded(field, name))
            {
                return false;
            }
            continue;
        }
        if (field == "Parameters" || field == "Tags") && value.is_empty() {
            continue; // an empty list
        }
        let Some((item, name)) = item(field) else {
            return false;
        };
        items.entry(item).or_default().insert(name, value.as_str());
    }
    let mut named = BTreeSet::new();
    let mut lists = BTreeMap::<&str, usize>::new();
    for (item, fields) in &items {
        let list = item.split('.').next().unwrap_or_default();
        *lists.entry(list).or_default() += 1;
        let name = if list == "Tags" {
            let key = fields.get("Key").filter(|key| !key.is_empty());
            // Condition keys compare it in lower case.
            let name = key.map(|key| format!("tag {}", key.to_lowercase()));
            name.filter(|_| fields.contains_key("Value"))
        } else {
            let previous = fields.get("UsePreviousValue").copied().unwrap_or_default();
            let clear = SWITCHES.contains(&previous)
                && fields.contains_key("ParameterValue") != (previous == "true");
            let name = fields.get("ParameterKey").filter(|_| clear);
            name.map(|name| (*name).to_owned())
        };
        if !name.is_some_and(|name| named.insert(name)) {
            return false;
        }
    }
    for (list, length) in lists {
        // A gap could end the list for one of them.
        let whole = (1..=length).all(|i| items.contains_key(format!("{list}.member.{i}").as_str()));
        if form.has(list) || !whole {
            return false;
        }
    }
    let previous = form.get("UsePreviousTemplate");
    let sources = [
        form.has("TemplateBody"),
        form.has("TemplateURL"),
        previous == "true",
    ];
    sources.into_iter().filter(|stated| *stated).count() <= 1 && SWITCHES.contains(&previous)
}

/// The parameters whose value a request states, and those that keep their value.
pub fn parameters(form: &Form) -> (BTreeMap<String, String>, Vec<String>) {
    let (mut given, mut kept) = (BTreeMap::new(), Vec::new());
    for (field, _) in form.iter() {
        let member = field.strip_suffix(".ParameterKey");
        let Some(member) = member.filter(|member| member.starts_with("Parameters.member.")) else {
            continue;
        };
        let name = form.get(field);
        if form.get(&format!("{member}.UsePreviousValue")) == "true" {
            kept.push(name.to_owned());
        } else {
            let value = form.get(&format!("{member}.ParameterValue"));
            given.insert(name.to_owned(), value.to_owned());
        }
    }
    (given, kept)
}

/// The tags in a request, if it states any.
pub fn tags(form: &Form) -> Option<BTreeMap<String, String>> {
    form.iter().find(|(field, _)| field.starts_with("Tags"))?;
    let keys = form
        .iter()
        .filter_map(|(field, _)| Some((field.strip_suffix(".Key")?, form.get(field))))
        .filter(|(member, _)| member.starts_with("Tags.member."));
    let value = |member: &str| form.get(&format!("{member}.Value")).to_owned();
    Some(
        keys.map(|(member, name)| (name.to_owned(), value(member)))
            .collect(),
    )
}

/// The name in the ID of a stack, or the name itself.
pub fn stack_name(stack: &str) -> &str {
    match stack.split('/').collect::<Vec<_>>()[..] {
        [arn, name, _] if arn.starts_with("arn:") => name,
        _ => stack,
    }
}

#[test]
fn an_unclear_request_has_no_meaning() {
    let clear = |text: &str| reads_one_way(&Form::parse(text).unwrap());
    let base = "Action=UpdateStack&StackName=s&";
    for (more, want) in [
        ("TemplateBody=x", true),
        (
            "UsePreviousTemplate=true&Parameters.member.1.ParameterKey=a&Parameters.member.1.UsePreviousValue=true",
            true,
        ),
        ("Tags.member.1.Key=a&Tags.member.1.Value=", true),
        ("Tags=&Parameters=", true),
        ("TemplateBody=x&TemplateURL=y", false),
        ("TemplateBody=x&TemplateBody=y", false),
        ("templatebody=x", false),
        ("UsePreviousTemplate=yes", false),
        ("Tags.member.1.Key=a", false),
        ("Tags.member.2.Key=a&Tags.member.2.Value=b", false),
        ("Tags.member.01.Key=a&Tags.member.01.Value=b", false),
        (
            "Tags.member.1.Key=a&Tags.member.1.Value=b&Tags.member.2.Key=A&Tags.member.2.Value=b",
            false,
        ),
        ("Tags=&Tags.member.1.Key=a&Tags.member.1.Value=b", false),
        ("Parameters.member.1.ParameterKey=a", false),
        (
            "Parameters.member.1.ParameterKey=a&Parameters.member.1.ParameterValue=1&Parameters.member.1.UsePreviousValue=true",
            false,
        ),
        (
            "Parameters.member.1.ParameterKey=a&Parameters.member.1.ResolvedValue=1",
            false,
        ),
    ] {
        assert_eq!(clear(&format!("{base}{more}")), want, "{more}");
    }
    assert_eq!(
        stack_name("arn:aws:cloudformation:us-east-1:0:stack/s/1"),
        "s"
    );
}
