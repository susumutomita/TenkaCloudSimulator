//! Pure validation for local Sakura IaaS directory reads.
#[derive(Default, Clone, Copy)]
pub enum Order {
    #[default]
    Catalog,
    Id,
    DescendingId,
    Name,
    DescendingName,
}

/// Decoded list options. Count zero is unbounded within this fixed directory.
#[derive(Default, Clone)]
pub struct Search<'a> {
    pub from: i64,
    pub count: i64,
    pub name_words: alloc::vec::Vec<alloc::string::String>,
    pub region_id: Option<&'a str>,
    pub order: Order,
    pub include: &'a [alloc::string::String],
    pub exclude: &'a [alloc::string::String],
}

#[derive(Debug, PartialEq, Eq)]
pub enum Error {
    UnsupportedResource,
    UnsupportedQuery,
    QueryLimit,
    InvalidQuery,
    UnsupportedOperation,
    InvalidId,
    GetOnly,
    DetailQuery,
    InvalidPage,
    InvalidRegionFilter,
    NotFound(&'static str),
}

pub fn options<'a>(
    from: i64,
    count: i64,
    region_id: Option<&'a str>,
    name: Option<&str>,
    sort: &[alloc::string::String],
    include: &'a [alloc::string::String],
    exclude: &'a [alloc::string::String],
) -> Result<Search<'a>, Error> {
    let order = match sort {
        [] => Order::Catalog,
        [s] if s == "ID" => Order::Id,
        [s] if s == "-ID" => Order::DescendingId,
        [s] if s == "Name" => Order::Name,
        [s] if s == "-Name" => Order::DescendingName,
        _ => return Err(Error::UnsupportedQuery),
    };
    if region_id.is_some_and(|s| s.is_empty() || !s.bytes().all(|b| b.is_ascii_digit())) {
        return Err(Error::UnsupportedQuery);
    }
    const MAX_TERMS: usize = 100;
    let name_words: alloc::vec::Vec<_> = name
        .unwrap_or_default()
        .split_whitespace()
        .take(MAX_TERMS + 1)
        .map(str::to_lowercase)
        .collect();
    let mut terms = name_words.len().max(usize::from(name.is_some()))
        + usize::from(region_id.is_some())
        + sort.len()
        + include.len()
        + exclude.len();
    if terms > MAX_TERMS {
        return Err(Error::InvalidQuery);
    }
    for pattern in include.iter().chain(exclude) {
        if pattern.is_empty() {
            return Err(Error::InvalidQuery);
        }
        // Consecutive stars form one wildcard in Go's selection grammar.
        terms += pattern
            .split(|ch| ch != '*')
            .filter(|part| !part.is_empty())
            .count();
    }
    if terms > MAX_TERMS {
        return Err(Error::InvalidQuery);
    }
    Ok(Search {
        name_words,
        from,
        count,
        region_id,
        order,
        include,
        exclude,
    })
}
/// Match a complete dotted field path. Only '*' has special meaning.
pub fn selects(pattern: &str, path: &str) -> bool {
    let Some((prefix, rest)) = pattern.split_once('*') else {
        return pattern == path;
    };
    let Some(mut tail) = path.strip_prefix(prefix) else {
        return false;
    };
    let mut parts = rest.split('*');
    let suffix = parts.next_back().unwrap_or_default();
    for part in parts {
        let Some((_, remaining)) = tail.split_once(part) else {
            return false;
        };
        tail = remaining;
    }
    tail.ends_with(suffix)
}

pub fn page(path: &str, search: &Search<'_>) -> Result<(), Error> {
    if search.from < 0 || search.count < 0 {
        return Err(Error::InvalidPage);
    }
    if search.region_id.is_some() && path != "zone" {
        return Err(Error::InvalidRegionFilter);
    }
    Ok(())
}
impl Search<'_> {
    pub fn matches(&self, region_id: Option<&str>, name: &str) -> bool {
        if self.region_id.is_some() && self.region_id != region_id {
            return false;
        }
        if self.name_words.is_empty() {
            return true;
        }
        let lower = name.to_lowercase();
        self.name_words.iter().all(|word| lower.contains(word))
    }
}

pub fn detail(method: &str, suffix: Option<&str>, query: bool) -> Result<Option<i64>, Error> {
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
    if id.is_some() && query {
        return Err(Error::DetailQuery);
    }
    Ok(id)
}
