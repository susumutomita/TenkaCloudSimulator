//! Check each precondition before the adapter reads the next set of rows.
pub const MAX_OBJECT_BYTES: usize = 8 << 20;
pub const MAX_STORED_BYTES: usize = 64 << 20;
pub const MAX_BUCKETS: usize = 1000;
pub const MAX_OBJECTS: usize = 10_000;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Error {
    pub code: &'static str,
    pub message: &'static str,
}

impl Error {
    const fn new(code: &'static str, message: &'static str) -> Self {
        Self { code, message }
    }
}

pub fn bucket<T>(value: Option<T>) -> Result<T, Error> {
    value.ok_or(Error::new(
        "NoSuchBucket",
        "The specified bucket does not exist.",
    ))
}

pub fn object<T>(value: Option<T>) -> Result<T, Error> {
    value.ok_or(Error::new("NoSuchKey", "The specified key does not exist."))
}

pub fn create(existing: Option<&str>, region: &str) -> Result<(), Error> {
    if let Some(current) = existing {
        return Err(if current == region {
            Error::new(
                "BucketAlreadyOwnedByYou",
                "The bucket already exists in this simulator.",
            )
        } else {
            Error::new(
                "BucketAlreadyExists",
                "A bucket with this name already exists.",
            )
        });
    }
    Ok(())
}
pub fn bucket_capacity(count: i64) -> Result<(), Error> {
    if count >= MAX_BUCKETS as i64 {
        return Err(Error::new(
            "ServiceUnavailable",
            "Simulator bucket limit reached.",
        ));
    }
    Ok(())
}
pub fn delete_bucket(occupied: bool) -> Result<(), Error> {
    if occupied {
        return Err(Error::new(
            "BucketNotEmpty",
            "Delete all objects before deleting this bucket.",
        ));
    }
    Ok(())
}
pub fn object_size(size: usize) -> Result<(), Error> {
    if size > MAX_OBJECT_BYTES {
        return Err(Error::new(
            "EntityTooLarge",
            "Object exceeds the 8 MiB simulator limit.",
        ));
    }
    Ok(())
}
pub fn preconditions(old: Option<&str>, if_match: &str, if_none_match: &str) -> Result<(), Error> {
    let matches = |value: &str| old.is_some_and(|etag| value == "*" || value == etag);
    if (!if_match.is_empty() && !matches(if_match))
        || (!if_none_match.is_empty() && matches(if_none_match))
    {
        return Err(Error::new(
            "PreconditionFailed",
            "An object precondition failed.",
        ));
    }
    Ok(())
}
pub fn capacity(total: i64, count: i64, old: Option<i64>, size: usize) -> Result<(), Error> {
    let old_size = old.unwrap_or_default();
    if total - old_size > MAX_STORED_BYTES as i64 - i64::try_from(size).unwrap_or(i64::MAX)
        || (old.is_none() && count >= MAX_OBJECTS as i64)
    {
        return Err(Error::new(
            "ServiceUnavailable",
            "Simulator storage limit reached.",
        ));
    }
    Ok(())
}
