//! Which data plane actions a policy gives for every device, by the examples
//! of the official page "AWS IoT policies overly permissive".
use tenka_sim_aws_catalog::{
    attach::text,
    dispatch::Fields,
    raw::{Raw, json_object},
};

/// Actions, with the start of the resources that name one device and the
/// characters that are wildcards there.
struct Group {
    device: &'static str,
    wildcards: &'static [char],
    actions: &'static [&'static str],
}

/// iot:Receive is absent because the page calls its wildcards compliant: a
/// device receives only what it may subscribe to.
const GROUPS: &[Group] = &[
    Group {
        device: "client/",
        wildcards: &['*', '?'],
        actions: &["iot:Connect"],
    },
    Group {
        device: "topic/$aws/things/",
        wildcards: &['*', '?'],
        actions: &["iot:Publish"],
    },
    Group {
        device: "topicfilter/$aws/things/",
        wildcards: &['*', '?', '+', '#'],
        actions: &["iot:Subscribe"],
    },
    Group {
        device: "thing/",
        wildcards: &['*', '?'],
        actions: &[
            "iot:DeleteThingShadow",
            "iot:GetThingShadow",
            "iot:UpdateThingShadow",
            "iotjobsdata:DescribeJobExecution",
            "iotjobsdata:GetPendingJobExecutions",
            "iotjobsdata:StartNextPendingJobExecution",
            "iotjobsdata:UpdateJobExecution",
        ],
    },
];

/// The actions that the Allow statements of a policy document give for every
/// device. A statement without Action or Resource counts as "*". Deny
/// statements are not weighed against it.
pub(super) fn broad(region: &str, account: &str, document: &str) -> Vec<&'static str> {
    // CreatePolicy stores only objects, and takes any case for this member.
    let policy = json_object(document.as_bytes()).unwrap_or_default();
    let statements = policy
        .iter()
        .rfind(|(name, _)| name.eq_ignore_ascii_case("Statement"))
        .map(|(_, value)| match value {
            Raw::Array(many) => many.as_slice(),
            one => std::slice::from_ref(one),
        })
        .unwrap_or_default();
    let mut given = Vec::new();
    for statement in statements {
        let Raw::Object(statement) = statement else {
            continue;
        };
        if text(statement, "Effect") != "Allow" {
            continue;
        }
        let (actions, resources) = (
            patterns(statement.get("Action")),
            patterns(statement.get("Resource")),
        );
        let attached = attached(statement.get("Condition"));
        for group in GROUPS {
            if !resources
                .iter()
                .any(|resource| covers(region, account, resource, group, attached))
            {
                continue;
            }
            for action in group.actions {
                let gives = |pattern: &&str| glob(&pattern.to_lowercase(), &action.to_lowercase());
                if !given.contains(action) && actions.iter().any(gives) {
                    given.push(*action);
                }
            }
        }
    }
    given
}

/// An Action or Resource element is a text or a list of them.
fn patterns(element: Option<&Raw>) -> Vec<&str> {
    match element {
        None | Some(Raw::Null) => vec!["*"],
        Some(Raw::String(one)) => vec![one],
        Some(Raw::Array(many)) => many
            .iter()
            .map(|item| match item {
                Raw::String(text) => text.as_str(),
                _ => "",
            })
            .collect(),
        Some(_) => Vec::new(),
    }
}

/// Whether the condition ties a connection to the thing that the client
/// certificate is attached to.
fn attached(condition: Option<&Raw>) -> bool {
    let member = |value: Option<&Raw>| match value {
        Some(Raw::Object(fields)) => fields.clone(),
        _ => Fields::new(),
    };
    member(member(condition).get("Bool"))
        .iter()
        .find(|(key, _)| key.eq_ignore_ascii_case("iot:Connection.Thing.IsAttached"))
        .is_some_and(|(_, value)| matches!(shown(value).to_lowercase().as_str(), "true" | "[true]"))
}

fn shown(value: &Raw) -> String {
    match value {
        Raw::Bool(value) => value.to_string(),
        Raw::String(text) => text.clone(),
        Raw::Array(items) => {
            let items = items.iter().map(shown).collect::<Vec<_>>();
            format!("[{}]", items.join(" "))
        }
        _ => String::new(),
    }
}

/// Whether a resource names every device of this Region and account: its first
/// wildcard stands at, or before, the place of the device name.
/// ${iot:ClientId} is whatever the client sends, so without the condition
/// above the official page equates it with "*".
fn covers(region: &str, account: &str, resource: &str, group: &Group, attached: bool) -> bool {
    let target = format!("arn:aws:iot:{region}:{account}:{}", group.device);
    let (have, want) = (
        resource.splitn(6, ':').collect::<Vec<_>>(),
        target.splitn(6, ':').collect::<Vec<_>>(),
    );
    let (mut resource, mut target) = (resource, target.as_str());
    if have.len() == 6 {
        if (0..5).any(|i| !glob(have[i], want[i])) {
            return false;
        }
        (resource, target) = (have[5], want[5]);
        if group.device == "client/" && resource == "client/${iot:ClientId}" {
            return !attached;
        }
    }
    resource
        .find(group.wildcards)
        .is_some_and(|at| target.starts_with(&resource[..at]))
}

/// Match a pattern with * and ? against a whole text.
fn glob(pattern: &str, text: &str) -> bool {
    let (pattern, text) = (
        pattern.chars().collect::<Vec<_>>(),
        text.chars().collect::<Vec<_>>(),
    );
    // After a mismatch, the last star takes one more character.
    let (mut star, mut i, mut j) = (None, 0, 0);
    while j < text.len() {
        match pattern.get(i) {
            Some(&c) if c == '?' || c == text[j] => (i, j) = (i + 1, j + 1),
            Some('*') => {
                star = Some((i, j));
                i += 1;
            }
            _ => {
                let Some((at, mark)) = star else {
                    return false;
                };
                star = Some((at, mark + 1));
                (i, j) = (at + 1, mark + 1);
            }
        }
    }
    pattern[i..].iter().all(|c| *c == '*')
}
