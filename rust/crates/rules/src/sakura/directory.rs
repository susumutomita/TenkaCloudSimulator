//! Pure validation for local Sakura IaaS directory reads.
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
    sort: &[alloc::string::String],
    include: &[alloc::string::String],
) -> Result<Search<'a>, Error> {
    let order = match sort {
        [] => Order::Catalog,
        [s] if s == "ID" => Order::Id,
        [s] if s == "-ID" => Order::DescendingId,
        _ => return Err(Error::UnsupportedQuery),
    };
    let name_only = match include {
        [] => false,
        [s] if s == "Name" => true,
        _ => return Err(Error::UnsupportedQuery),
    };
    if region_id.is_some_and(|s| s.is_empty() || !s.bytes().all(|b| b.is_ascii_digit())) {
        return Err(Error::UnsupportedQuery);
    }
    Ok(Search {
        from,
        count,
        region_id,
        order,
        name_only,
    })
}
pub fn page(path: &str, search: Search<'_>) -> Result<(), Error> {
    if search.from < 0 || search.count < 0 {
        return Err(Error::InvalidPage);
    }
    if search.region_id.is_some() && path != "zone" {
        return Err(Error::InvalidRegionFilter);
    }
    Ok(())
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
