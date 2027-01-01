use super::{Decision, Policy, PolicyContext, Statement};
use Decision::{Allowed, BoundaryDeny, ExplicitDeny, ImplicitDeny};
use alloc::{borrow::ToOwned, string::String, vec, vec::Vec};

const USER: &str = "aws:userid";

// Go uses strings.EqualFold for context and variable lookup. Unicode simple
// folding equates σ and ς, but never expands ß to two characters.
pub(super) fn equal_fold(a: &str, b: &str) -> bool {
    fn fold(c: char) -> u32 {
        unicode_case_mapping::case_folded(c).map_or(c as u32, |v| v.get())
    }
    a.chars().map(fold).eq(b.chars().map(fold))
}

// strings.ToLower maps one rune at a time. The first scalar of the Unicode
// lowercase mapping also gives the simple lowercase of dotted capital I.
pub fn lower(text: &str) -> String {
    text.chars()
        .map(|c| match unicode_case_mapping::to_lowercase(c)[0] {
            0 => c,
            code => char::from_u32(code).unwrap_or(c),
        })
        .collect()
}

/// Upper case as the reference has it: one character for one, so that a
/// character whose upper case is several stays.
pub fn upper(text: &str) -> String {
    text.chars()
        .map(|c| {
            let mut mapped = c.to_uppercase();
            let first = mapped.next().unwrap_or(c);
            if mapped.next().is_none() {
                return first;
            }
            // Greek vowels with iota subscript also have a simple form.
            match unicode_case_mapping::to_titlecase(c) {
                [code, 0, 0] if code != 0 => char::from_u32(code).unwrap_or(c),
                _ => c,
            }
        })
        .collect()
}

struct Context<'a> {
    values: Option<&'a PolicyContext>,
    absent: Option<&'a [&'a str]>,
}
impl Context<'_> {
    fn value(&self, key: &str) -> Option<&str> {
        let mut entries = self
            .values?
            .iter()
            .filter(|(name, _)| equal_fold(name, key));
        let (_, value) = entries.next()?;
        (entries.next().is_none() && value.len() <= 4096 && !value.contains('\0')).then_some(value)
    }
    fn known(&self, key: &str) -> bool {
        let Some(absent) = self.absent else {
            return self.values.is_some();
        };
        self.value(key).is_some()
            || absent.iter().any(|name| {
                equal_fold(name, key)
                    || (name.ends_with('/')
                        && key.len() > name.len()
                        && key
                            .get(..name.len())
                            .is_some_and(|prefix| equal_fold(name, prefix)))
            })
    }
}

#[derive(Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
enum Fit {
    No,
    Possible,
    Yes,
}
use Fit::*;

/// Only syntax in the pattern can introduce wildcards. Keep substituted
/// user IDs intact, even if they contain '?' or '*' or another variable.
enum Token<'a> {
    Literal(&'a str),
    One,
    Many,
}
fn matches(pattern: &str, value: &str, user: Option<&str>, glob: bool) -> bool {
    let mut tokens = Vec::new();
    let mut pattern = pattern;
    while !pattern.is_empty() {
        if pattern.starts_with("${") {
            let Some((variable, rest)) = pattern.split_once('}') else {
                return false;
            };
            if !equal_fold(variable, "${aws:userid") {
                return false;
            }
            let Some(user) = user.filter(|id| !id.is_empty()) else {
                return false;
            };
            tokens.push(Token::Literal(user));
            pattern = rest;
        } else {
            let c = pattern.chars().next().unwrap();
            let (head, rest) = pattern.split_at(c.len_utf8());
            tokens.push(match c {
                '*' if glob => Token::Many,
                '?' if glob => Token::One,
                _ => Token::Literal(head),
            });
            pattern = rest;
        }
    }
    // Only the most recent star needs to expand if a suffix fails.
    let mut retry = None;
    let mut pos = 0;
    let mut tail = value;
    loop {
        match tokens.get(pos) {
            None if tail.is_empty() => return true,
            Some(Token::Many) => {
                retry = Some((pos + 1, tail));
            }
            Some(Token::One) if !tail.is_empty() => {
                tail = &tail[tail.chars().next().unwrap().len_utf8()..]
            }
            Some(Token::Literal(text)) if tail.starts_with(text) => tail = &tail[text.len()..],
            _ => {
                let Some((resume, base)) = retry else {
                    return false;
                };
                let Some(first) = base.chars().next() else {
                    return false;
                };
                tail = &base[first.len_utf8()..];
                retry = Some((resume, tail));
                pos = resume;
                continue;
            }
        }
        pos += 1;
    }
}

fn arn(pattern: &str, value: &str, id: Option<&str>) -> bool {
    let mut actual = value.splitn(6, ':');
    pattern
        .splitn(6, ':')
        .all(|p| actual.next().is_some_and(|v| matches(p, v, id, true)))
}

impl Statement {
    fn action_matches(&self, action: &str) -> bool {
        self.action
            .iter()
            .any(|p| matches(&lower(p), action, None, true))
    }

    fn resource_matches(&self, resource: &str, ctx: &Context) -> Fit {
        let user = ctx.value(USER);
        self.resource
            .iter()
            .map(|pattern| {
                if pattern.contains("${") && !ctx.known(USER) {
                    let mut unknown = String::new();
                    let mut text = pattern.as_str();
                    while let Some((prefix, variable)) = text.split_once("${") {
                        unknown.push_str(prefix);
                        unknown.push('*');
                        let Some((_, rest)) = variable.split_once('}') else {
                            return No;
                        };
                        text = rest;
                    }
                    unknown.push_str(text);
                    if matches(&unknown, resource, None, true) {
                        Possible
                    } else {
                        No
                    }
                } else if matches(pattern, resource, user, true) {
                    Yes
                } else {
                    No
                }
            })
            .max()
            .unwrap_or(No)
    }

    fn conditions(&self, ctx: &Context) -> Fit {
        let mut result = Yes;
        for (op, terms) in &self.condition {
            for (key, wants) in terms {
                if !ctx.known(key) || (wants.iter().any(|p| p.contains("${")) && !ctx.known(USER)) {
                    result = Possible;
                    continue;
                }
                let Some(actual) = ctx.value(key) else {
                    return No;
                };
                let id = ctx.value(USER);
                if !wants.iter().any(|p| match op.as_str() {
                    "ArnLike" | "ArnEquals" => arn(p, actual, id),
                    _ => matches(p, actual, id, op == "StringLike"),
                }) {
                    return No;
                }
            }
        }
        result
    }
}

fn decide(statements: &[Statement], action: &str, resource: &str, ctx: &Context) -> Decision {
    let mut decision = ImplicitDeny;
    for s in statements {
        if !s.action_matches(action) {
            continue;
        }
        let fit = s.conditions(ctx).min(s.resource_matches(resource, ctx));
        // Unknowns can neither establish a grant nor erase a possible denial.
        if fit == No {
            continue;
        }
        if s.effect == "Deny" {
            return ExplicitDeny;
        }
        if fit == Yes {
            decision = Allowed;
        }
    }
    decision
}

impl Policy {
    pub fn evaluate(&self, action: &str, resource: &str) -> Decision {
        self.evaluate_with_context(action, resource, None)
    }

    /// Some denotes a complete provider snapshot. None means no context support.
    pub fn evaluate_with_context(
        &self,
        action: &str,
        resource: &str,
        values: Option<&PolicyContext>,
    ) -> Decision {
        self.decide(
            action,
            resource,
            Context {
                values,
                absent: None,
            },
        )
    }

    /// A partial snapshot can identify known-absent keys or entire families ending in '/'.
    pub fn evaluate_known(
        &self,
        action: &str,
        resource: &str,
        values: &PolicyContext,
        absent: &[&str],
    ) -> Decision {
        self.decide(
            action,
            resource,
            Context {
                values: Some(values),
                absent: Some(absent),
            },
        )
    }

    fn decide(&self, action: &str, resource: &str, context: Context) -> Decision {
        let action = lower(action);
        let result = decide(
            self.statement.as_deref().unwrap_or_default(),
            &action,
            resource,
            &context,
        );
        let Some(boundary) = &self.boundary else {
            return result;
        };
        if result == ExplicitDeny {
            return result;
        }
        match decide(boundary, &action, resource, &context) {
            Allowed => result,
            ExplicitDeny => ExplicitDeny,
            _ => BoundaryDeny,
        }
    }

    /// Restrict repeated checks to one action, retaining an empty boundary.
    pub fn about(&self, action: &str) -> Self {
        let mut projected = self.clone();
        let lower = lower(action);
        for list in [&mut projected.statement, &mut projected.boundary]
            .into_iter()
            .flatten()
        {
            list.retain_mut(|s| {
                if !s.action_matches(&lower) {
                    return false;
                }
                s.action = vec![action.to_owned()];
                true
            });
        }
        projected
    }
}
