//! The pages of one list, up to the number of items that the console shows.
use super::{call::Source, services};
use anyhow::{Result, bail};
use serde_json::{Map, Value};
use std::collections::BTreeSet;

const MOST: usize = 500;
/// The most names that one BatchGetProjects call takes.
const BATCH: usize = 100;

/// The few attributes that the console shows. A measurement that the emulator leaves
/// out is null, because zero is a value of its own.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct Item {
    /// The Region that the ID or ARN of the item names, or nothing if that identity
    /// does not fit the item. None if the item has no such identity.
    pub home: Option<String>,
    pub fields: Map<String, Value>,
}

impl Item {
    pub fn of<const N: usize>(fields: [(&str, Value); N]) -> Self {
        let fields = fields.map(|(name, value)| (name.to_owned(), value));
        Self {
            home: None,
            fields: fields.into_iter().collect(),
        }
    }

    pub fn at_home(mut self, region: String) -> Self {
        self.home = Some(region);
        self
    }

    pub fn name(&self) -> &str {
        self.fields["name"].as_str().unwrap_or_default()
    }

    /// Whether a part of the identity is empty.
    fn nameless(&self) -> bool {
        ["name", "id", "arn"]
            .iter()
            .any(|key| self.fields.get(*key).is_some_and(|value| value == ""))
    }
}

/// The items and the token of the next page, which is empty at the end.
pub type Page = (Vec<Item>, String);

type Describe = fn(&Source<'_>, Vec<Item>) -> Result<Vec<Item>>;

/// How to read the main resource of a service. Where a page has only names, `describe`
/// turns them into items. A resource that was deleted since then has none.
pub struct Listing {
    pub service: &'static str,
    /// The Region of the signature does not matter.
    pub global: bool,
    /// The emulator lists these resources of every Region in each one.
    every_region: bool,
    /// Two of these resources in one Region never have the same name.
    unique_name: bool,
    page: fn(&Source<'_>, &str) -> Result<Page>,
    describe: Option<Describe>,
}

const fn listing(service: &'static str, page: fn(&Source<'_>, &str) -> Result<Page>) -> Listing {
    Listing {
        service,
        global: false,
        every_region: false,
        unique_name: false,
        page,
        describe: None,
    }
}

pub static LISTINGS: [Listing; 9] = [
    Listing {
        unique_name: true,
        ..listing("cloudformation", services::stacks)
    },
    Listing {
        every_region: true,
        describe: Some(services::describe_projects),
        ..listing("codebuild", services::projects)
    },
    Listing {
        every_region: true,
        ..listing("cognito-idp", services::user_pools)
    },
    Listing {
        describe: Some(services::describe_tables),
        ..listing("dynamodb", services::tables)
    },
    Listing {
        global: true,
        ..listing("iam", services::roles)
    },
    listing("lambda", services::functions),
    Listing {
        every_region: true,
        ..listing("logs", services::log_groups)
    },
    Listing {
        global: true,
        ..listing("s3", services::buckets)
    },
    listing("states", services::state_machines),
];

impl Listing {
    /// Follows the pages and describes no resource beyond the limit. The second value
    /// tells that a resource or a candidate was left unread. A page token that comes
    /// back would never end the list.
    pub fn read(&self, source: &Source<'_>, region: &str) -> Result<(Vec<Item>, bool)> {
        let (mut items, mut token) = (Vec::new(), String::new());
        let (mut seen, mut names) = (BTreeSet::new(), BTreeSet::new());
        loop {
            let (mut page, next) = (self.page)(source, &token)?;
            if page.iter().any(Item::nameless) {
                bail!("the AWS Emulator listed a resource without its name");
            }
            if !next.is_empty() && !seen.insert(next.clone()) {
                bail!("the AWS Emulator repeated a page token");
            }
            while !page.is_empty() && items.len() < MOST {
                // A page that needs no description is filtered as a whole, so that a row
                // of another Region never counts as one left out.
                let mut part = match self.describe {
                    Some(_) => {
                        let size = page.len().min(MOST - items.len()).min(BATCH);
                        let rest = page.split_off(size);
                        std::mem::replace(&mut page, rest)
                    }
                    None => std::mem::take(&mut page),
                };
                if let Some(describe) = self.describe {
                    part = describe(source, part)?;
                }
                for mut item in part {
                    let home = item.home.take();
                    if home
                        .as_deref()
                        .is_some_and(|home| home.is_empty() || home != region && !self.every_region)
                    {
                        bail!(
                            "the AWS Emulator listed a resource with the identity of another one"
                        );
                    }
                    if !names.insert(item.name().to_owned()) && self.unique_name {
                        bail!("the AWS Emulator listed two resources with the same name");
                    }
                    if home.is_none_or(|home| home == region) {
                        items.push(item);
                    }
                }
            }
            if items.len() >= MOST {
                let more = items.len() > MOST || !page.is_empty() || !next.is_empty();
                items.truncate(MOST);
                return Ok((items, more));
            }
            if next.is_empty() {
                return Ok((items, false));
            }
            token = next;
        }
    }
}
