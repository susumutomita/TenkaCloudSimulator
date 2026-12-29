// SPDX-License-Identifier: MIT
// Historical notice for the replaced Kumo adaptations: Copyright (c) 2025 sivchari.
// See third_party/KUMO-LICENSE.txt and third_party/kumo-apigateway.json.
//! REST path segments are data. Outer slashes affect greedy captures only.
use super::{Failure, Result, bad};
use alloc::{collections::BTreeMap, string::String, vec::Vec};

pub type Parameters = BTreeMap<String, String>;

pub fn split_path(path: &str) -> Vec<&str> {
    match path.trim_matches('/') {
        "" => Vec::new(),
        s => s.split('/').collect(),
    }
}

pub struct RequestPath<'a> {
    segments: Vec<&'a str>,
    trailing: &'a str,
}
impl<'a> RequestPath<'a> {
    pub fn parse(path: &'a str) -> Self {
        Self {
            segments: split_path(path),
            trailing: &path[path.trim_end_matches('/').len()..],
        }
    }

    pub fn match_path(&self, template: &str) -> Option<(Parameters, usize)> {
        let parts = split_path(template);
        let mut captures = Parameters::new();
        let mut literals = 0;
        for (i, part) in parts.iter().enumerate() {
            let value = *self.segments.get(i)?;
            let Some(name) = part.strip_prefix('{').and_then(|s| s.strip_suffix('}')) else {
                if *part != value {
                    return None;
                }
                literals += 1;
                continue;
            };
            if let Some(name) = name.strip_suffix('+') {
                if name.is_empty() || i + 1 != parts.len() {
                    return None;
                }
                let rest = self.segments[i..].join("/") + self.trailing;
                captures.insert(name.into(), rest);
                return Some((captures, literals));
            }
            if name.is_empty() {
                return None;
            }
            captures.insert(name.into(), value.into());
        }
        (parts.len() == self.segments.len()).then_some((captures, literals))
    }
}

fn rank(template: &str) -> Vec<u8> {
    split_path(template)
        .into_iter()
        .map(|s| {
            if s.ends_with("+}") {
                0
            } else if s.starts_with('{') {
                1
            } else {
                2
            }
        })
        .collect()
}

fn missing(message: &'static str) -> Failure {
    Failure("MissingAuthenticationTokenException", message)
}

// Compare segment ranks left to right and retain snapshot order for ties.
// Only the winning resource gets to choose a method.
pub fn select<'a, T>(
    path: &str,
    candidates: impl IntoIterator<Item = (&'a str, T)>,
) -> Result<(T, Parameters)> {
    if !path.starts_with('/') || path.contains(['?', '#', '\0']) || path.len() > 1024 {
        return Err(bad("Invalid local REST invocation path."));
    }
    let request = RequestPath::parse(path);
    let mut best = None;
    for (template, resource) in candidates {
        let Some((params, _)) = request.match_path(template) else {
            continue;
        };
        let candidate = rank(template);
        if best
            .as_ref()
            .is_none_or(|(current, _)| candidate > *current)
        {
            best = Some((candidate, (resource, params)));
        }
    }
    best.map(|(_, matched)| matched)
        .ok_or_else(|| missing("No deployed resource matches this path."))
}

pub fn method<'a, T>(
    methods: &'a BTreeMap<String, T>,
    name: &str,
    integrated: impl FnOnce(&T) -> bool,
) -> Result<&'a T> {
    methods
        .get(name)
        .or_else(|| methods.get("ANY"))
        .filter(|m| integrated(m))
        .ok_or_else(|| missing("No deployed method matches this request."))
}
