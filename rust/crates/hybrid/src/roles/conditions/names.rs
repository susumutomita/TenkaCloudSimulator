//! Names that the emulator gives to a resource while it creates it, because only the
//! service knows the ARN in AWS.
use super::{
    settle::{Grant, Granted},
    statement::{Field, Statement, covers_all},
};
use crate::{
    provision::json::{self, Html, Json},
    roles::policy::{Name, text, texts},
};

/// What the emulator asks for instead of an ARN.
pub struct OtherName {
    service: String,
    /// The start of the ARN in AWS.
    start: String,
    /// The emulator's name, or its start.
    named: String,
    /// It covers all of these names.
    pattern: String,
}

/// The part of the emulator's name for that of an ARN of WAF.
fn web_name(kind: &str) -> &str {
    match kind {
        "webacl" => "web-acl",
        "ipset" => "ip-set",
        "regexpatternset" => "regex-pattern-set",
        "rulegroup" => "rule-group",
        _ => "",
    }
}

/// The names of the resources of a service that the emulator asks for a permission on.
/// The parts of a user pool are user-pool-client/<name>, where Amazon Cognito asks for
/// a permission on the pool. The name of a part does not tell its pool, so a refusal
/// for some pools then applies to the parts of all pools. A web ACL is web-acl/<name>,
/// where the ARN has the scope and the ID, too.
pub fn other_names(service: &str, paths: &[String], region: &str, account: &str) -> Vec<OtherName> {
    let mut names = Vec::new();
    if service == "cognito-idp" {
        let parts = format!("arn:aws:cognito:{region}:{account}:user-pool-");
        names.push(OtherName {
            service: service.into(),
            start: format!("arn:aws:cognito-idp:{region}:{account}:userpool/"),
            pattern: format!("{parts}*"),
            named: parts,
        });
    }
    for path in paths {
        let parts: Vec<_> = path.split('/').collect();
        let [_, kind, name, ..] = parts[..] else {
            continue;
        };
        let arn = format!("arn:aws:{service}:{region}:{account}:");
        let named = format!("{arn}{}/{name}", web_name(kind));
        names.push(OtherName {
            service: service.into(),
            start: format!("{arn}{path}"),
            pattern: named.clone(),
            named,
        });
    }
    names
}

impl OtherName {
    /// What a grant says about the other name.
    fn about(&self, grant: &Grant) -> About {
        let Some(found) = json::parse(grant.resources.as_bytes()) else {
            return About::Nothing;
        };
        let Some(resources) = texts(&found.json) else {
            return About::Nothing;
        };
        let resources: Vec<_> = resources.into_iter().map(str::to_owned).collect();
        let every = covers_all(Name::Resource, &resources, &self.start);
        let asterisk = format!("{}*", self.start);
        let some = || {
            resources
                .iter()
                .any(|pattern| overlap(&without_variables(pattern), &asterisk))
        };
        if grant.field == Field::NotResource {
            return if grant.allow || every {
                About::Nothing
            } else {
                About::Some
            };
        }
        if covers_all(Name::Resource, &resources, &self.named) {
            About::Nothing // The statement itself covers the name.
        } else if every {
            About::Every
        } else if !grant.allow && some() {
            About::Some
        } else {
            About::Nothing
        }
    }

    /// States for the other name what a role may do with every resource whose ARN has
    /// this start.
    pub fn repeat(&self, statements: &[Statement], granted: &mut Granted) {
        let service = &self.service;
        let start = format!("{service}:");
        let own = granted.iter().filter(|one| one.pattern.starts_with(&start));
        let mut grants: Vec<_> = own.cloned().collect();
        for statement in statements {
            if statement.condition.is_some() || statement.allow && statement.literal {
                continue;
            }
            let mut add = |pattern: &str| {
                grants.push(Grant {
                    allow: statement.allow,
                    field: statement.field,
                    resources: statement.resources.clone(),
                    pattern: pattern.into(),
                });
            };
            if statement.actions.is_empty() && !statement.allow && !statement.leaves_out(service) {
                add(&format!("{service}:*"));
            }
            for action in &statement.actions {
                let prefix = action.split(':').next().unwrap_or_default();
                if action == "*" || overlap(&prefix.to_lowercase(), service) {
                    add(action);
                }
            }
        }
        let resources = text(&Json::String(self.pattern.clone()), Html::Keep);
        // The refusals for some of the resources.
        let mut partial = Vec::new();
        let mut allowed = false;
        for grant in grants {
            let about = self.about(&grant);
            let named = Grant {
                field: Field::Resource,
                resources: resources.clone(),
                ..grant
            };
            match about {
                About::Nothing => {}
                About::Some => partial.push(named),
                About::Every => {
                    allowed |= named.allow;
                    granted.insert(named);
                }
            }
        }
        if allowed {
            granted.extend(partial);
        }
    }
}

/// Which of the resources with the start a grant is about.
enum About {
    Nothing,
    Some,
    Every,
}

/// The pattern with an asterisk for each variable.
fn without_variables(pattern: &str) -> String {
    let mut out = String::new();
    let mut rest = pattern;
    while let Some((before, after)) = rest.split_once("${") {
        out.push_str(before);
        match after.split_once('}') {
            Some((_, after)) => {
                out.push('*');
                rest = after;
            }
            None => {
                out.push_str("${");
                rest = after;
            }
        }
    }
    out + rest
}

/// Whether a text can match both patterns.
fn overlap(a: &str, b: &str) -> bool {
    let (a, b) = (a.as_bytes(), b.as_bytes());
    // `reached[j]` tells whether the read part of `a` overlaps the first `j` characters
    // of `b`.
    let mut reached = vec![false; b.len() + 1];
    for i in 0..=a.len() {
        let mut before = false; // `reached[j - 1]` for one character of `a` less
        for j in 0..=b.len() {
            let last = reached[j];
            let left = i.checked_sub(1).map(|i| a[i]);
            let right = j.checked_sub(1).map(|j| b[j]);
            reached[j] = i + j == 0
                || left == Some(b'*') && (last || j > 0 && reached[j - 1])
                || right == Some(b'*') && (reached[j - 1] || i > 0 && last)
                || before
                    && left.is_some()
                    && right.is_some()
                    && (left == right || left == Some(b'?') || right == Some(b'?'));
            before = last;
        }
    }
    reached[b.len()]
}

#[test]
fn two_patterns_overlap_if_one_text_matches_both() {
    for (a, b, want) in [
        ("", "", true),
        ("a*", "*b", true),
        ("a?c", "ab*", true),
        ("a", "b", false),
        ("arn:?:x/*", "arn:aws:x/1*", false),
        ("cog*", "cognito-idp", true),
        ("*", "", true),
        ("?", "", false),
    ] {
        assert_eq!(overlap(a, b), want, "{a} {b}");
        assert_eq!(overlap(b, a), want, "{b} {a}");
    }
    assert_eq!(without_variables("a${b}c${d"), "a*c${d");
}
