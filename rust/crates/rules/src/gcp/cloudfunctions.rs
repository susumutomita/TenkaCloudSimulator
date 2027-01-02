//! Decisions for Cloud Functions v2 metadata only.
use alloc::{collections::BTreeMap, string::String};

pub fn valid_id(id: &str) -> bool {
    let bytes = id.as_bytes();
    (4..=63).contains(&bytes.len())
        && bytes[0].is_ascii_lowercase()
        && !id.ends_with('-')
        && bytes
            .iter()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || *b == b'-')
}

pub fn page_size(text: &str) -> Result<usize, &'static str> {
    const LIMIT: usize = 50;
    if text.is_empty() {
        return Ok(LIMIT);
    }
    match text.parse::<i32>() {
        Ok(0) => Ok(LIMIT),
        Ok(n) if n > 0 => Ok(LIMIT.min(n as usize)),
        _ => Err("pageSize must be a whole number that is not negative."),
    }
}

/// Only explicit, metadata-only masks can skip deployment. An absent mask
/// includes buildConfig in Go and must go through the full patch handler.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum MetadataMask {
    Description,
    Labels,
    Both,
}

impl MetadataMask {
    pub fn parse(mask: &str) -> Option<Self> {
        let mut description = false;
        let mut labels = false;
        for (index, path) in mask.split(',').enumerate() {
            if index >= 32 || path.len() > 128 {
                return None;
            }
            match path.trim() {
                "description" => description = true,
                "labels" => labels = true,
                _ => return None,
            }
        }
        match (description, labels) {
            (true, true) => Some(Self::Both),
            (true, false) => Some(Self::Description),
            (false, true) => Some(Self::Labels),
            _ => None,
        }
    }

    pub fn merge(
        self,
        description: &mut String,
        labels: &mut BTreeMap<String, String>,
        given: String,
        given_labels: BTreeMap<String, String>,
    ) -> Result<(), &'static str> {
        if self != Self::Labels {
            if given.chars().count() > 1000 {
                return Err("The description has more than 1000 characters.");
            }
            *description = given;
        }
        if self != Self::Description {
            *labels = given_labels;
        }
        Ok(())
    }
}
