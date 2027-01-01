//! VPC and subnet filter names and the EC2 wildcard language.
use super::{BTreeMap, BTreeSet, Failure, Resource, Result, Subnet, index, invalid};

pub(super) const VPC: &[&str] = &[
    "cidr",
    "cidr-block-association.association-id",
    "cidr-block-association.cidr-block",
    "cidr-block-association.state",
    "dhcp-options-id",
    "ipv6-cidr-block-association.association-id",
    "ipv6-cidr-block-association.ipv6-cidr-block",
    "ipv6-cidr-block-association.ipv6-pool",
    "ipv6-cidr-block-association.state",
    "is-default",
    "owner-id",
    "state",
    "vpc-id",
];

pub(super) const SUBNET: &[&str] = &[
    "availability-zone",
    "availability-zone-id",
    "cidr-block",
    "default-for-az",
    "ipv6-cidr-block-association.association-id",
    "ipv6-cidr-block-association.ipv6-cidr-block",
    "ipv6-cidr-block-association.state",
    "ipv6-native",
    "map-public-ip-on-launch",
    "owner-id",
    "state",
    "subnet-arn",
    "subnet-id",
    "vpc-id",
];
#[derive(Default)]
pub(super) struct Members {
    names: BTreeMap<usize, String>,
    values: BTreeMap<usize, BTreeMap<usize, String>>,
}

fn clip(name: &str) -> String {
    if name.len() <= 256 {
        return name.to_owned();
    }
    let end = name.floor_char_boundary(256);
    format!("{}{}...", &name[..end], "\u{fffd}".repeat(256 - end))
}

impl Members {
    pub fn take(&mut self, key: &str, value: &str) -> bool {
        let Some((member, suffix)) = key.strip_prefix("Filter.").and_then(|s| s.split_once('.'))
        else {
            return false;
        };
        let Some(n) = index(member, 2) else {
            return false;
        };
        if suffix == "Name" {
            self.names.insert(n, value.into());
        } else if let Some(i) = suffix.strip_prefix("Value.").and_then(|s| index(s, 3)) {
            self.values.entry(n).or_default().insert(i, value.into());
        } else {
            return false;
        }
        true
    }
    pub fn parse(mut self, names: &[&str], aliases: &[(&str, &str)]) -> Result<Vec<Filter>> {
        let mut filters = Vec::new();
        for i in 1..=self.names.len().max(self.values.len()) {
            let values = self.values.remove(&i).unwrap_or_default();
            if values.keys().copied().ne(1..=values.len()) {
                return Err(invalid(
                    "Filter values must be numbered from 1 without gaps.",
                ));
            }
            filters.push(Filter {
                name: self.names.remove(&i).unwrap_or_default(),
                values: values.into_values().collect(),
                exact: BTreeSet::new(),
                patterns: Vec::new(),
            });
        }
        Self::validate(filters, names, aliases)
    }
    fn validate(
        mut filters: Vec<Filter>,
        known: &[&str],
        aliases: &[(&str, &str)],
    ) -> Result<Vec<Filter>> {
        let mut count = 0;
        let mut wild = 0;
        for filter in &mut filters {
            if let Some((_, canonical)) = aliases.iter().find(|(alias, _)| *alias == filter.name) {
                filter.name = (*canonical).into();
            }
            let name = filter.name.as_str();
            if !known.contains(&name)
                && name != "tag-key"
                && name.strip_prefix("tag:").is_none_or(str::is_empty)
            {
                return Err(invalid(&format!(
                    "The filter '{}' is invalid or is not evaluated by the simulator; use {}, tag-key or tag:<key>.",
                    clip(name),
                    known.join(", ")
                )));
            }
            if filter.values.is_empty() {
                return Err(invalid(&format!(
                    "The filter '{}' needs a value.",
                    clip(name)
                )));
            }
            count += filter.values.len();
            for value in &filter.values {
                let length = value.chars().count();
                if length > 255 {
                    return Err(invalid(&format!(
                        "A value of the filter '{}' has more than 255 characters.",
                        clip(name)
                    )));
                }
                let mut literal = String::new();
                let mut pattern = Vec::new();
                let mut chars = value.chars();
                while let Some(c) = chars.next() {
                    let c = match c {
                        '*' => {
                            pattern.push(Part::Many);
                            continue;
                        }
                        '?' => {
                            pattern.push(Part::Optional);
                            continue;
                        }
                        '\\' => {
                            if let Some(next) = chars.next() {
                                next
                            } else {
                                break;
                            }
                        }
                        other => other,
                    };
                    literal.push(c);
                    pattern.push(Part::Text(c));
                }
                if literal.chars().count() == pattern.len() {
                    filter.exact.insert(literal);
                } else {
                    wild += length;
                    filter.patterns.push(pattern);
                }
            }
        }
        if filters.len() > 50 || count > 200 || wild > 1000 {
            return Err(Failure::invalid(
                "FilterLimitExceeded",
                "A request has at most 50 filters with 200 values together, and its values with wildcards at most 1000 characters together.",
            ));
        }
        Ok(filters)
    }
}

enum Part {
    Many,
    Optional,
    Text(char),
}

// A '?' consumes zero or one Unicode scalar. Keep reachable positions in
// parallel so a sequence of wildcards never causes recursive backtracking.
fn matches(pattern: &[Part], text: &str) -> bool {
    let chars: Vec<_> = text.chars().collect();
    let mut reached = vec![false; chars.len() + 1];
    reached[0] = true;
    for part in pattern {
        match part {
            Part::Many => {
                for i in 1..reached.len() {
                    let prior = reached[i - 1];
                    reached[i] |= prior;
                }
            }
            Part::Optional => {
                for i in (1..reached.len()).rev() {
                    let prior = reached[i - 1];
                    reached[i] |= prior;
                }
            }
            Part::Text(c) => {
                for i in (1..reached.len()).rev() {
                    reached[i] = reached[i - 1] && chars[i - 1] == *c;
                }
                reached[0] = false;
            }
        }
    }
    reached[chars.len()]
}

pub(in crate::ec2) struct Filter {
    pub name: String,
    pub values: Vec<String>,
    exact: BTreeSet<String>,
    patterns: Vec<Vec<Part>>,
}

impl Filter {
    pub(in crate::ec2) fn catalog(
        filters: impl Iterator<Item = (String, Vec<String>)>,
        known: &[&str],
    ) -> Result<Vec<Self>> {
        Members::validate(
            filters
                .map(|(name, values)| Self {
                    name,
                    values,
                    exact: BTreeSet::new(),
                    patterns: Vec::new(),
                })
                .collect(),
            known,
            &[],
        )
    }

    pub(in crate::ec2) fn test(&self, s: &str) -> bool {
        self.exact.contains(s) || self.patterns.iter().any(|p| matches(p, s))
    }

    fn shared(
        &self,
        tags: &BTreeMap<String, String>,
        ipv6: &[(String, String)],
        vpc: &str,
    ) -> bool {
        let test = |s: &str| self.test(s);
        if let Some(key) = self.name.strip_prefix("tag:") {
            return tags.get(key).is_some_and(|s| test(s));
        }
        match self.name.as_str() {
            "tag-key" => tags.keys().any(|s| test(s)),
            "owner-id" => test("000000000000"),
            "state" => test("available"),
            "vpc-id" => test(vpc),
            "ipv6-cidr-block-association.association-id" => ipv6.iter().any(|(id, _)| test(id)),
            "ipv6-cidr-block-association.ipv6-cidr-block" => {
                ipv6.iter().any(|(_, block)| test(block))
            }
            "ipv6-cidr-block-association.state" => !ipv6.is_empty() && test("associated"),
            _ => false,
        }
    }

    pub fn subnet(&self, s: &Subnet) -> bool {
        match self.name.as_str() {
            "availability-zone" => self.test(&s.az),
            "availability-zone-id" => self.test(&s.zone_id),
            "cidr-block" => self.test(&s.cidr),
            "default-for-az" | "ipv6-native" => self.test("false"),
            "map-public-ip-on-launch" => self.test(if s.public_ipv4 == Some(true) {
                "true"
            } else {
                "false"
            }),
            "subnet-arn" => self.test(&s.arn),
            "subnet-id" => self.test(&s.id),
            _ => self.shared(&s.tags, &s.ipv6, &s.vpc),
        }
    }
    pub fn selected(&self, v: &Resource) -> bool {
        let test = |s: &str| self.test(s);
        match self.name.as_str() {
            "cidr" => test(&v.cidr),
            "dhcp-options-id" => test(if v.dhcp_options.is_empty() {
                "default"
            } else {
                &v.dhcp_options
            }),
            "is-default" => test("false"),
            "cidr-block-association.association-id" => v.ipv4.iter().any(|(id, _)| test(id)),
            "cidr-block-association.cidr-block" => v.ipv4.iter().any(|(_, block)| test(block)),
            "cidr-block-association.state" => !v.ipv4.is_empty() && test("associated"),
            "ipv6-cidr-block-association.ipv6-pool" => !v.ipv6.is_empty() && test("Amazon"),
            _ => self.shared(&v.tags, &v.ipv6, &v.id),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn optional_scalar_and_escaped_wildcards() {
        let mut m = Members::default();
        assert!(m.take("Filter.1.Name", "tag:Name"));
        assert!(m.take("Filter.1.Value.1", r"a?b\**"));
        assert!(m.take("Filter.1.Value.2", r"\?"));
        let filters = m.parse(VPC, super::super::VPCS.aliases).ok().unwrap();
        let filter = &filters[0];
        assert!(filter.exact.contains("?"));
        let pattern = &filter.patterns[0];
        assert!(matches(pattern, "ab*"));
        assert!(matches(pattern, "a雪b*tail"));
        assert!(!matches(pattern, "a雪雪b*"));
        assert!(!matches(pattern, "ab"));
    }
}
