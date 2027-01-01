//! What a snapshot holds, how long it stays, and when it ends.
use super::{
    KeyValue, MAX_KEY_VALUE, ROW, Refusal, Tags, check_tags, filter::Matcher, invalid, tag_size,
};
use alloc::{collections::BTreeMap, format, string::String, vec::Vec};

pub const MAX_SIZE: i64 = 1 << 20;
pub const MAX_COUNT: i64 = 100;
const DAY: i64 = 24 * 60 * 60;
const SHORTEST: i64 = 60 * 60;

pub fn default_retention(free: bool) -> i64 {
    if free { 7 * DAY } else { 30 * DAY }
}

fn longest_retention(free: bool) -> i64 {
    if free { 7 * DAY } else { 90 * DAY }
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Selection {
    pub key: String,
    pub label: Option<String>,
    pub tags: Vec<String>,
}

/// What the creator of a snapshot asks for.
#[derive(Debug, Default)]
pub struct Draft {
    pub filters: Vec<Selection>,
    pub composition: Option<String>,
    /// Seconds.
    pub retention: Option<i64>,
    pub tags: Tags,
    pub description: Option<String>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Composition {
    Key,
    KeyLabel,
}

impl Composition {
    pub fn name(self) -> &'static str {
        match self {
            Self::Key => "key",
            Self::KeyLabel => "key_label",
        }
    }
}

impl Draft {
    /// Check a draft. The result is the composition and the retention in seconds.
    pub fn check(&self, free: bool) -> Result<(Composition, i64), Refusal> {
        if !(1..=3).contains(&self.filters.len()) {
            return Err(invalid("filters", "A snapshot has 1 to 3 filters."));
        }
        if self.filters.iter().any(|f| f.key.is_empty()) {
            return Err(invalid("filters", "Every filter needs a key."));
        }
        let composition = match self.composition.as_deref() {
            None | Some("key") => Composition::Key,
            Some("key_label") => Composition::KeyLabel,
            Some(_) => {
                return Err(invalid(
                    "composition_type",
                    "The composition type is 'key' or 'key_label'.",
                ));
            }
        };
        let retention = self.retention.unwrap_or(default_retention(free));
        let longest = longest_retention(free);
        if !(SHORTEST..=longest).contains(&retention) {
            return Err(invalid(
                "retention_period",
                format!(
                    "The retention period is from {SHORTEST} to {longest} seconds in this tier."
                ),
            ));
        }
        check_tags(&self.tags)?;
        if tag_size(&self.tags) + self.description.as_ref().map_or(0, String::len) > MAX_KEY_VALUE {
            return Err(invalid(
                "entity",
                "The tags and the description have at most 10 KB.",
            ));
        }
        Ok((composition, retention))
    }
}

/// The key-values of a new snapshot. With the composition "key", the last
/// filter that selects a key wins.
pub struct Capture {
    composition: Composition,
    /// By the key, and by the label where the composition keeps both.
    chosen: BTreeMap<(String, Option<String>), (String, i64)>,
}

impl Capture {
    pub fn new(composition: Composition) -> Self {
        Self {
            composition,
            chosen: BTreeMap::new(),
        }
    }

    /// Read the filter with this number.
    pub fn matcher(&self, number: usize, filter: &Selection) -> Result<Matcher, Refusal> {
        let at = format!("filters[{number}].");
        let label = filter.label.as_deref().unwrap_or_default();
        let matcher = Matcher::new(
            &at,
            filter.key.as_bytes(),
            Some(label.as_bytes()),
            filter.tags.iter().map(String::as_bytes),
            false,
        )?;
        let one_label = matcher.label.as_ref().and_then(|f| f.single()).is_some();
        if self.composition == Composition::Key && !one_label {
            return Err(invalid(
                &format!("{at}label"),
                "A filter that matches several labels needs the composition type 'key_label'.",
            ));
        }
        Ok(matcher)
    }

    pub fn add(&mut self, kv: &KeyValue) {
        let label = (self.composition == Composition::KeyLabel).then(|| kv.label.clone());
        self.chosen
            .insert((kv.key.clone(), label), (kv.etag.clone(), kv.size() as i64));
    }

    /// The number of key-values and their size.
    pub fn measure(&self) -> Result<(i64, i64), Refusal> {
        let size = self.chosen.values().map(|(_, size)| size).sum();
        if size > MAX_SIZE {
            return Err(Refusal::LargeSnapshot);
        }
        Ok((self.chosen.len() as i64, size))
    }

    pub fn etags(&self) -> Vec<&str> {
        self.chosen
            .values()
            .map(|(etag, _)| etag.as_str())
            .collect()
    }
}

/// What a snapshot counts in the limit of all stores. `about` is the size of
/// everything that describes it.
pub fn cost(items: i64, size: i64, about: usize) -> i64 {
    size + ROW * (items + 1) + about as i64
}

pub fn status(expires: Option<i64>) -> &'static str {
    if expires.is_some() {
        "archived"
    } else {
        "ready"
    }
}

/// Archive a snapshot, which sets its end, or take that back. The result is the
/// new end, or None when the snapshot has the status already.
pub fn change(
    wanted: &str,
    expires: Option<i64>,
    retention: i64,
    now: i64,
) -> Result<Option<Option<i64>>, Refusal> {
    match wanted {
        "ready" | "archived" if wanted == status(expires) => Ok(None),
        "ready" => Ok(Some(None)),
        "archived" => Ok(Some(Some(now + retention * 1000))),
        _ => Err(invalid("status", "The status is 'ready' or 'archived'.")),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::azure::appconfig::Content;

    fn kv(label: &str) -> KeyValue {
        KeyValue {
            key: "color".into(),
            label: label.into(),
            etag: label.into(),
            locked: false,
            modified: 0,
            content: Content::default(),
        }
    }

    #[test]
    fn the_last_filter_wins_unless_the_snapshot_keeps_labels() {
        for (composition, want) in [
            (Composition::Key, &["test"][..]),
            (Composition::KeyLabel, &["prod", "test"]),
        ] {
            let mut capture = Capture::new(composition);
            capture.add(&kv("prod"));
            capture.add(&kv("test"));
            assert_eq!(capture.etags(), want);
            assert_eq!(capture.measure().unwrap().0, want.len() as i64);
        }
        let any = Selection {
            key: "*".into(),
            label: Some("*".into()),
            tags: Vec::new(),
        };
        let capture = Capture::new(Composition::Key);
        assert!(
            matches!(capture.matcher(1, &any), Err(Refusal::Invalid(name, _)) if name == "filters[1].label")
        );
        assert!(Capture::new(Composition::KeyLabel).matcher(1, &any).is_ok());
    }

    #[test]
    fn retention_follows_the_tier_and_the_end_follows_retention() {
        let draft = |retention| Draft {
            filters: [Selection {
                key: "a".into(),
                ..Selection::default()
            }]
            .into(),
            retention,
            ..Draft::default()
        };
        for (free, retention, want) in [
            (true, None, Some(7 * DAY)),
            (false, None, Some(30 * DAY)),
            (true, Some(7 * DAY + 1), None),
            (false, Some(90 * DAY), Some(90 * DAY)),
            (false, Some(3599), None),
        ] {
            assert_eq!(draft(retention).check(free).ok().map(|v| v.1), want);
        }
        assert_eq!(change("archived", None, 3600, 5), Ok(Some(Some(3_600_005))));
        assert_eq!(change("archived", Some(7), 3600, 5), Ok(None));
        assert_eq!(change("ready", Some(7), 3600, 5), Ok(Some(None)));
        assert!(change("failed", None, 3600, 5).is_err());
    }
}
