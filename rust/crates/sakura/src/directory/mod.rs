//! Read-only facility and plan metadata for the configured Sakura zone.
//! Call after provider admission. The transport owns the zone prefix, body
//! limits and error envelope. Unmapped search options fail closed.
mod catalog;
mod http;
pub use http::Scope;

struct Directory {
    path: &'static str,
    kind: &'static str,
    rows: &'static [Row],
}

struct Row {
    id: i64,
    region_id: Option<&'static str>,
    name: &'static str,
    body: &'static str,
    name_only: &'static str,
}

use serde::Deserialize;
use tenka_sim_rules::sakura::directory::{self as rules, Error, Filters, Order, Search};

#[derive(Default, Deserialize, PartialEq)]
#[serde(default, deny_unknown_fields, rename_all = "PascalCase")]
struct Options {
    from: i64,
    count: i64,
    filter: Filter,
    sort: Option<Keys>,
    include: Option<Keys>,
    exclude: Option<Keys>,
}

#[derive(Deserialize, PartialEq)]
#[serde(untagged)]
enum Keys {
    One(String),
    Many(Vec<String>),
}

impl Keys {
    fn list(&self) -> &[String] {
        match self {
            Self::One(key) => std::slice::from_ref(key),
            Self::Many(keys) => keys,
        }
    }
}
#[derive(Default, Deserialize, PartialEq)]
#[serde(default, deny_unknown_fields)]
struct Filter {
    #[serde(rename = "Region.ID", deserialize_with = "present")]
    region: Option<String>,
    #[serde(rename = "Name", deserialize_with = "present")]
    name: Option<Keys>,
    #[serde(rename = "ID", deserialize_with = "filter_ids")]
    ids: Option<Vec<String>>,
    #[serde(rename = "Description", deserialize_with = "present")]
    description: Option<serde_json::Value>,
    #[serde(rename = "IsDummy", deserialize_with = "present")]
    dummy: Option<serde_json::Value>,
    #[serde(rename = "Region.Name", deserialize_with = "present")]
    region_name: Option<serde_json::Value>,
    #[serde(rename = "Region.Description", deserialize_with = "present")]
    region_description: Option<serde_json::Value>,
    #[serde(rename = "CPU", deserialize_with = "present")]
    cpu: Option<serde_json::Value>,
    #[serde(rename = "MemoryMB", deserialize_with = "present")]
    memory: Option<serde_json::Value>,
    #[serde(rename = "Commitment", deserialize_with = "present")]
    commitment: Option<serde_json::Value>,
    #[serde(rename = "Size.DisplaySize", deserialize_with = "present")]
    display_size: Option<serde_json::Value>,
    #[serde(rename = "Size.DisplaySuffix", deserialize_with = "present")]
    display_suffix: Option<serde_json::Value>,
    #[serde(rename = "Size.SizeMB", deserialize_with = "present")]
    size_mb: Option<serde_json::Value>,
}

impl Filter {
    fn fields(&self) -> impl Iterator<Item = (&'static str, &serde_json::Value)> {
        [
            ("Description", &self.description),
            ("IsDummy", &self.dummy),
            ("Region.Name", &self.region_name),
            ("Region.Description", &self.region_description),
            ("CPU", &self.cpu),
            ("MemoryMB", &self.memory),
            ("Commitment", &self.commitment),
            ("Size.DisplaySize", &self.display_size),
            ("Size.DisplaySuffix", &self.display_suffix),
            ("Size.SizeMB", &self.size_mb),
        ]
        .into_iter()
        .filter_map(|(key, value)| value.as_ref().map(|v| (key, v)))
    }
}

struct Condition {
    field: &'static str,
    words: Option<Vec<String>>,
    choices: Vec<String>,
}

fn scalar(value: &serde_json::Value) -> Result<String, Error> {
    match value {
        serde_json::Value::String(s) => Ok(s.to_lowercase()),
        serde_json::Value::Number(_) | serde_json::Value::Bool(_) => Ok(value.to_string()),
        _ => Err(Error::InvalidQuery),
    }
}

impl Condition {
    fn compile(path: &str, field: &'static str, value: &serde_json::Value) -> Result<Self, Error> {
        let supported = match path {
            "region" => field == "Description",
            "zone" => matches!(
                field,
                "Description" | "IsDummy" | "Region.Name" | "Region.Description"
            ),
            "product/server" => matches!(field, "CPU" | "MemoryMB" | "Commitment"),
            "product/disk" => field.starts_with("Size."),
            _ => false,
        };
        if !supported {
            return Err(Error::UnsupportedQuery);
        }
        let choices = match value.as_array() {
            Some(items) => items.iter().map(scalar).collect::<Result<Vec<_>, _>>()?,
            None => vec![scalar(value)?],
        };
        let words = value
            .as_str()
            .map(|s| s.split_whitespace().map(str::to_lowercase).collect());
        Ok(Self {
            field,
            words,
            choices,
        })
    }

    fn terms(&self) -> usize {
        self.words
            .as_ref()
            .map_or(self.choices.len(), |w| w.len().max(1))
    }

    fn matches(&self, row: &serde_json::Value) -> bool {
        let test = |v: &serde_json::Value| {
            let Ok(text) = scalar(v) else {
                return false;
            };
            if let Some(words) = &self.words
                && v.is_string()
            {
                return words.iter().all(|w| text.contains(w));
            }
            self.choices.contains(&text)
        };
        match self.field.split_once('.') {
            Some(("Size", field)) => row["Size"]
                .as_array()
                .is_some_and(|items| items.iter().any(|item| test(&item[field]))),
            Some((parent, field)) => test(&row[parent][field]),
            None => test(&row[self.field]),
        }
    }
}

// Only absence omits a condition. Explicit null is not a filter value.
fn present<'de, D: serde::Deserializer<'de>, T: Deserialize<'de>>(
    d: D,
) -> Result<Option<T>, D::Error> {
    T::deserialize(d).map(Some)
}

fn filter_ids<'de, D: serde::Deserializer<'de>>(d: D) -> Result<Option<Vec<String>>, D::Error> {
    #[derive(Deserialize)]
    #[serde(untagged)]
    enum Id {
        Text(String),
        Number(u64),
    }
    #[derive(Deserialize)]
    #[serde(untagged)]
    enum Ids {
        One(Id),
        Many(Vec<Id>),
    }
    let values = match Ids::deserialize(d)? {
        Ids::One(value) => vec![value],
        Ids::Many(values) => values,
    };
    Ok(Some(
        values
            .into_iter()
            .map(|v| match v {
                Id::Text(text) => text,
                Id::Number(n) => n.to_string(),
            })
            .collect(),
    ))
}

// Sakura uses path escaping even in the query. A literal plus stays a plus.
fn unescape(raw: &str) -> Result<String, Error> {
    let mut bytes = raw.bytes();
    let mut decoded = Vec::with_capacity(raw.len());
    while let Some(b) = bytes.next() {
        if b == b'%' {
            let mut nibble = || {
                bytes
                    .next()
                    .and_then(|c| char::from(c).to_digit(16))
                    .map(|v| v as u8)
                    .ok_or(Error::InvalidQuery)
            };
            decoded.push(nibble()? * 16 + nibble()?);
        } else {
            decoded.push(b);
        }
    }
    String::from_utf8(decoded).map_err(|_| Error::InvalidQuery)
}

fn literal(mut q: Options) -> Result<Options, Error> {
    q.filter.region = q.filter.region.as_deref().map(unescape).transpose()?;
    // Keep the legacy literal adapter limited to its original query forms.
    if q.filter.fields().next().is_some()
        || q.filter.ids.is_some()
        || matches!(q.filter.name, Some(Keys::Many(_)))
        || q.sort.as_ref().is_some_and(|keys| {
            keys.list().len() > 1 || keys.list().iter().any(|k| k.ends_with("Region.ID"))
        })
    {
        return Err(Error::UnsupportedQuery);
    }
    if let Some(Keys::One(name)) = &mut q.filter.name {
        *name = unescape(name)?;
    }
    Ok(q)
}

/// Escape only quotes in a literal SDK list query. Require the exact same
/// typed options after path decoding, including any SDK-escaped filter text.
pub fn literal_query(kind: &str, raw: &str) -> Option<String> {
    if raw.len() > 8192
        || !raw.starts_with('{')
        || !raw.ends_with('}')
        || !raw.contains('"')
        || raw.bytes().any(|b| b <= b' ' || b == b'#')
        || !catalog::DIRECTORIES.iter().any(|d| d.path == kind)
    {
        return None;
    }
    let original = literal(serde_json::from_str(raw).ok()?).ok()?;
    let encoded = raw.replace('"', "%22");
    let decoded = serde_json::from_str::<Options>(&unescape(&encoded).ok()?).ok()?;
    (original == decoded).then_some(encoded)
}

/// Called with the admitted relative path and the original URI query.
pub fn response(method: &str, path: &str, query: Option<&str>) -> Result<String, Error> {
    let Some(raw) = query.filter(|q| !q.is_empty()) else {
        return read(method, path, None, &[]);
    };
    if raw.len() > 8192 {
        return Err(Error::QueryLimit);
    }
    // The SDK sends literal JSON with escaped filter values. Browsers
    // escape the whole query instead. Decode each representation once.
    let q = match serde_json::from_str::<Options>(raw) {
        Ok(q) => literal(q)?,
        Err(_) => serde_json::from_str(&unescape(raw)?).map_err(|_| Error::InvalidQuery)?,
    };
    let fields = q
        .filter
        .fields()
        .map(|(key, v)| Condition::compile(path, key, v))
        .collect::<Result<Vec<_>, _>>()?;
    let search = rules::options(
        q.from,
        q.count,
        Filters {
            field_terms: fields.iter().map(Condition::terms).sum(),
            region_id: q.filter.region.as_deref(),
            ids: q.filter.ids.as_deref(),
            name: match &q.filter.name {
                Some(Keys::One(v)) => Some(v),
                _ => None,
            },
            exact_names: match &q.filter.name {
                Some(Keys::Many(v)) => Some(v),
                _ => None,
            },
        },
        q.sort.as_ref().map_or(&[], Keys::list),
        q.include.as_ref().map_or(&[], Keys::list),
        q.exclude.as_ref().map_or(&[], Keys::list),
    )?;
    read(method, path, Some(search), &fields)
}
impl Directory {
    fn page(&self, search: &Search<'_>, fields: &[Condition]) -> Result<(usize, Vec<&Row>), Error> {
        rules::page(self.path, search)?;
        let mut rows: Vec<_> = self
            .rows
            .iter()
            .filter(|r| search.matches(r.id, r.region_id, r.name))
            .collect();
        if !fields.is_empty() {
            rows.retain(|row| {
                let data = serde_json::from_str(row.body).expect("generated directory JSON");
                fields.iter().all(|condition| condition.matches(&data))
            });
        }
        // Stable sorts from the last key preserve ties in catalog order.
        for key in search.order.iter().rev() {
            match key {
                Order::RegionId => {
                    rows.sort_by_key(|r| r.region_id.and_then(|s| s.parse::<i64>().ok()))
                }
                Order::DescendingRegionId => rows.sort_by_key(|r| {
                    std::cmp::Reverse(r.region_id.and_then(|s| s.parse::<i64>().ok()))
                }),
                Order::Name => rows.sort_by_key(|r| r.name),
                Order::DescendingName => rows.sort_by_key(|r| std::cmp::Reverse(r.name)),
                Order::Id => rows.sort_by_key(|r| r.id),
                Order::DescendingId => rows.sort_by_key(|r| std::cmp::Reverse(r.id)),
            }
        }
        let total = rows.len();
        let start = usize::try_from(search.from).unwrap_or(total).min(total);
        rows.drain(..start);
        if search.count != 0 {
            rows.truncate(usize::try_from(search.count).unwrap_or(total));
        }
        Ok((total, rows))
    }
}

impl Row {
    fn project(&self, search: &Search<'_>) -> Result<std::borrow::Cow<'static, str>, Error> {
        if search.exclude.is_empty() {
            match search.include {
                [] => return Ok(self.body.into()),
                [key] if key == "Name" => return Ok(self.name_only.into()),
                _ => {}
            }
        }
        // Read only the generated public row. Filter, sort and paging have
        // already consumed the original fields before projection.
        let mut row = serde_json::from_str(self.body).map_err(|_| Error::InvalidQuery)?;
        if !search.include.is_empty() {
            pick(&mut row, "", search.include, true);
        }
        if !search.exclude.is_empty() {
            pick(&mut row, "", search.exclude, false);
        }
        Ok(row.to_string().into())
    }
}

// Array elements share the field path of their container. Inclusion drops
// unmatched branches. Exclusion keeps the container even when it is empty.
fn pick(value: &mut serde_json::Value, path: &str, keys: &[String], include: bool) -> bool {
    match value {
        serde_json::Value::Object(fields) => {
            fields.retain(|key, child| {
                let next = if path.is_empty() {
                    key.to_owned()
                } else {
                    format!("{path}.{key}")
                };
                if keys.iter().any(|pattern| rules::selects(pattern, &next)) {
                    include
                } else {
                    pick(child, &next, keys, include)
                }
            });
            !include || !fields.is_empty()
        }
        serde_json::Value::Array(children) => {
            children.retain_mut(|child| pick(child, path, keys, include));
            !include || !children.is_empty()
        }
        _ => !include,
    }
}

/// Relative path without a leading slash, e.g. "product/disk/4".
/// Pass None only when the raw query is empty, even for detail requests.
fn read(
    method: &str,
    path: &str,
    query: Option<Search<'_>>,
    fields: &[Condition],
) -> Result<String, Error> {
    let (directory, suffix) = catalog::DIRECTORIES
        .iter()
        .find_map(|d| {
            let rest = path.strip_prefix(d.path)?;
            if rest.is_empty() {
                Some((d, None))
            } else {
                Some((d, Some(rest.strip_prefix('/')?)))
            }
        })
        .ok_or(Error::UnsupportedResource)?;
    let id = rules::detail(method, suffix, query.is_some())?;
    let kind = directory.kind;
    if let Some(id) = id {
        let row = directory
            .rows
            .iter()
            .find(|r| r.id == id)
            .ok_or(Error::NotFound(kind))?;
        return Ok(format!(r#"{{"{kind}":{},"is_ok":true}}"#, row.body));
    }
    let search = query.unwrap_or_default();
    let (total, rows) = directory.page(&search, fields)?;
    let count = rows.len();
    // Only generated JSON fragments and validated integers enter this envelope.
    let items = rows
        .iter()
        .map(|row| row.project(&search))
        .collect::<Result<Vec<_>, _>>()?
        .join(",");
    Ok(format!(
        r#"{{"From":{},"Count":{count},"Total":{total},"{kind}s":[{items}],"is_ok":true}}"#,
        search.from
    ))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn zones(query: serde_json::Value) -> serde_json::Value {
        let encoded = query
            .to_string()
            .bytes()
            .map(|b| format!("%{b:02X}"))
            .collect::<String>();
        let body = response("GET", "zone", Some(&encoded)).unwrap();
        serde_json::from_str(&body).unwrap()
    }

    #[test]
    fn name_choices_are_exact_case_insensitive_and_intersect_ids() {
        let page = zones(serde_json::json!({
            "Filter": {"Name": ["TK1A", "is1b", "tk", "is1a"], "ID": ["21001", 21002, 31002]},
            "Include": "ID"
        }));
        assert_eq!(
            page["Zones"],
            serde_json::json!([{"ID":"21001"},{"ID":"31002"}])
        );
        assert_eq!(
            zones(serde_json::json!({"Filter":{"ID":"210"}}))["Total"],
            0
        );
        assert_eq!(zones(serde_json::json!({"Filter":{"Name":[]}}))["Total"], 0);
    }

    #[test]
    fn catalog_fields_filter_before_projection_and_paging() {
        use serde_json::json;
        let page = zones(
            json!({"Filter":{"IsDummy":true,"Region.Name":"東京","Description":"sandbox"},"Include":"Name"}),
        );
        assert_eq!(page["Zones"], json!([{"Name":"tk1v"}]));
        let page =
            zones(json!({"Filter":{"IsDummy":false,"Region.Description":["石狩"]},"Count":1}));
        assert_eq!(page["Total"], 3);
        assert_eq!(page["Count"], 1);
        for (path, filter) in [
            ("region", json!({"Description":"東京"})),
            (
                "product/server",
                json!({"CPU":2,"MemoryMB":4096,"Commitment":"standard"}),
            ),
            (
                "product/disk",
                json!({"Size.DisplaySize":20,"Size.SizeMB":20480,"Size.DisplaySuffix":"gb"}),
            ),
        ] {
            let q = json!({"Filter":filter})
                .to_string()
                .bytes()
                .map(|v| format!("%{v:02X}"))
                .collect::<String>();
            let data: serde_json::Value =
                serde_json::from_str(&response("GET", path, Some(&q)).unwrap()).unwrap();
            assert_eq!(data["Total"], 1);
        }
    }

    #[test]
    fn sort_keys_break_ties_before_paging_and_projection() {
        let page = zones(serde_json::json!({
            "Sort": ["Region.ID", "-Name"], "From": 1, "Count": 3, "Include":"Name"
        }));
        assert_eq!(page["Total"], 6);
        assert_eq!(
            page["Zones"],
            serde_json::json!([{"Name":"tk1b"},{"Name":"tk1a"},{"Name":"is1c"}])
        );
    }

    #[test]
    fn choices_and_each_sort_key_count_towards_the_same_limit() {
        let names = vec!["tk1a".to_owned(); 97];
        let ids = ["21001".to_owned()];
        let sort = ["Name".into(), "-ID".into()];
        let filters = || Filters {
            ids: Some(&ids),
            exact_names: Some(&names),
            ..Filters::default()
        };
        assert!(rules::options(0, 0, filters(), &sort, &[], &[]).is_ok());
        assert!(matches!(
            rules::options(0, 0, filters(), &sort, &["ID".into()], &[]),
            Err(Error::InvalidQuery)
        ));
    }

    #[test]
    fn name_words_share_the_search_budget_with_region_order_and_projection() {
        let include = ["Name".into()];
        let search = |name| {
            rules::options(
                0,
                0,
                Filters {
                    region_id: Some("310"),
                    name: Some(name),
                    ..Filters::default()
                },
                &["Name".into()],
                &include,
                &[],
            )
        };
        let words = "IS ".repeat(97);
        let options = search(&words).unwrap();
        assert!(options.matches(31002, Some("310"), "is1b"));
        assert!(!options.matches(31002, Some("210"), "is1b"));
        assert!(matches!(
            search(&"IS ".repeat(98)),
            Err(Error::InvalidQuery)
        ));
    }

    #[test]
    fn projection_preserves_array_paths_and_excludes_after_inclusion() {
        let mut value = serde_json::json!({
            "ID": "4", "Name": "SSD", "Size": [{"SizeMB": 20480, "DisplaySize": 20}]
        });
        pick(&mut value, "", &["ID".into(), "Size.*".into()], true);
        pick(&mut value, "", &["Size.Display*".into()], false);
        assert_eq!(
            value,
            serde_json::json!({"ID":"4","Size":[{"SizeMB":20480}]})
        );
        pick(&mut value, "", &["Size.*".into()], false);
        assert_eq!(value, serde_json::json!({"ID":"4","Size":[{}]}));
    }

    #[test]
    fn selection_budget_counts_names_and_wildcard_runs_across_both_lists() {
        let include = ["Region.**".to_owned(), "ID".to_owned()];
        let exclude = ["*Description".to_owned()];
        let options = |name| {
            rules::options(
                0,
                0,
                Filters {
                    name: Some(name),
                    ..Filters::default()
                },
                &[],
                &include,
                &exclude,
            )
        };
        let within = "x ".repeat(95);
        assert!(options(&within).is_ok());
        assert!(matches!(
            options(&"x ".repeat(96)),
            Err(Error::InvalidQuery)
        ));
        assert!(matches!(
            rules::options(0, 0, Filters::default(), &[], &[], &[String::new()]),
            Err(Error::InvalidQuery)
        ));
    }

    #[test]
    fn pages_borrow_catalog_rows_and_bound_work_by_directory_size() {
        for directory in catalog::DIRECTORIES {
            let mut search =
                rules::options(0, i64::MAX, Filters::default(), &["-ID".into()], &[], &[]).unwrap();
            let (total, rows) = directory.page(&search, &[]).unwrap();
            assert_eq!(total, directory.rows.len());
            assert_eq!(rows.len(), total);
            assert!(rows.windows(2).all(|pair| pair[0].id > pair[1].id));
            for row in rows {
                assert!(directory.rows.iter().any(|r| std::ptr::eq(r, row)));
            }
            search.from = i64::MAX;
            let (full_count, beyond_end) = directory.page(&search, &[]).unwrap();
            assert_eq!(full_count, total);
            assert!(beyond_end.is_empty());
        }
    }
}
