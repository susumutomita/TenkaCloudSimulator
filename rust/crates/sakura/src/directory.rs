//! Read-only facility and plan metadata for the configured Sakura zone.
//! Call after provider admission. The transport owns the zone prefix, body
//! limits, query decoding and error envelope. It must reject unmapped options.
mod catalog;

struct Directory {
    path: &'static str,
    kind: &'static str,
    rows: &'static [Row],
}

struct Row {
    id: i64,
    region_id: Option<&'static str>,
    body: &'static str,
    name_only: &'static str,
}

#[derive(Default, Clone, Copy)]
pub enum Order {
    #[default]
    Catalog,
    Id,
    DescendingId,
}

/// Decoded list options. Count zero is unbounded within this fixed directory.
#[derive(Default, Clone, Copy)]
pub struct Search<'a> {
    pub from: i64,
    pub count: i64,
    pub region_id: Option<&'a str>,
    pub order: Order,
    pub name_only: bool,
}

#[derive(Debug, PartialEq, Eq)]
pub enum Error {
    UnsupportedResource,
    UnsupportedOperation,
    InvalidId,
    GetOnly,
    DetailQuery,
    InvalidPage,
    InvalidRegionFilter,
    NotFound(&'static str),
}

impl Directory {
    fn page(&self, search: Search<'_>) -> Result<(usize, Vec<&Row>), Error> {
        if search.from < 0 || search.count < 0 {
            return Err(Error::InvalidPage);
        }
        if search.region_id.is_some() && self.path != "zone" {
            return Err(Error::InvalidRegionFilter);
        }
        let mut rows: Vec<_> = self
            .rows
            .iter()
            .filter(|r| search.region_id.is_none() || r.region_id == search.region_id)
            .collect();
        match search.order {
            Order::Catalog => {}
            Order::Id => rows.sort_by_key(|r| r.id),
            Order::DescendingId => rows.sort_by_key(|r| std::cmp::Reverse(r.id)),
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

/// Relative path without a leading slash, e.g. "product/disk/4".
/// Pass None only when the raw query is empty, even for detail requests.
pub fn read(method: &str, path: &str, query: Option<Search<'_>>) -> Result<String, Error> {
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
    let id = if let Some(suffix) = suffix {
        let (text, extra) = suffix
            .split_once('/')
            .map_or((suffix, false), |(s, _)| (s, true));
        if text.starts_with('0') || !text.bytes().all(|b| b.is_ascii_digit()) {
            return Err(Error::InvalidId);
        }
        let id = text.parse::<i64>().map_err(|_| Error::InvalidId)?;
        if extra {
            return Err(Error::UnsupportedOperation);
        }
        Some(id)
    } else {
        None
    };
    if method != "GET" {
        return Err(Error::GetOnly);
    }
    let kind = directory.kind;
    if let Some(id) = id {
        if query.is_some() {
            return Err(Error::DetailQuery);
        }
        let row = directory
            .rows
            .iter()
            .find(|r| r.id == id)
            .ok_or(Error::NotFound(kind))?;
        return Ok(format!(r#"{{"{kind}":{},"is_ok":true}}"#, row.body));
    }
    let search = query.unwrap_or_default();
    let (total, rows) = directory.page(search)?;
    let count = rows.len();
    // Only generated JSON fragments and validated integers enter this envelope.
    let items = rows
        .iter()
        .map(|r| {
            if search.name_only {
                r.name_only
            } else {
                r.body
            }
        })
        .collect::<Vec<_>>()
        .join(",");
    Ok(format!(
        r#"{{"From":{},"Count":{count},"Total":{total},"{kind}s":[{items}],"is_ok":true}}"#,
        search.from
    ))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn pages_borrow_catalog_rows_and_bound_work_by_directory_size() {
        for directory in catalog::DIRECTORIES {
            let mut search = Search {
                count: i64::MAX,
                order: Order::DescendingId,
                ..Search::default()
            };
            let (total, rows) = directory.page(search).unwrap();
            assert_eq!(total, directory.rows.len());
            assert_eq!(rows.len(), total);
            assert!(rows.windows(2).all(|pair| pair[0].id > pair[1].id));
            for row in rows {
                assert!(directory.rows.iter().any(|r| std::ptr::eq(r, row)));
            }
            search.from = i64::MAX;
            let (full_count, beyond_end) = directory.page(search).unwrap();
            assert_eq!(full_count, total);
            assert!(beyond_end.is_empty());
        }
    }
}
