//! S3 object version decisions. A suspended bucket still exposes the null
//! version identifier, but replaces that version on each unqualified write.
use super::{Failure, store};

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Mode {
    Unversioned,
    Enabled,
    Suspended,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Delete {
    Named,
    Purge,
    Marker,
}

impl Mode {
    pub fn from_status(status: &str) -> Self {
        match status {
            "" => Self::Unversioned,
            "Enabled" => Self::Enabled,
            _ => Self::Suspended,
        }
    }

    pub fn delete(self, id: &str) -> Delete {
        if !id.is_empty() {
            Delete::Named
        } else if self == Self::Unversioned {
            Delete::Purge
        } else {
            Delete::Marker
        }
    }

    pub fn visible_id<'a>(self, requested: &str, saved: &'a str) -> &'a str {
        if self == Self::Unversioned && requested.is_empty() {
            ""
        } else {
            saved
        }
    }
}

pub fn size(content_type_bytes: usize, bytes: usize) -> Result<(), Failure> {
    if content_type_bytes > 1024 {
        return Err(Failure::new(
            "InvalidArgument",
            "Content-Type exceeds the 1024-byte simulator limit.",
        ));
    }
    Ok(store::object_size(bytes)?)
}

pub fn class(explicit: &str, default: &str) -> Result<&'static str, Failure> {
    match if explicit.is_empty() {
        default
    } else {
        explicit
    } {
        "STANDARD" => Ok("STANDARD"),
        "INTELLIGENT_TIERING" => Ok("INTELLIGENT_TIERING"),
        _ if explicit.is_empty() => Err(Failure::new(
            "InternalError",
            "Saved S3 default storage class is invalid.",
        )),
        _ => Err(Failure::new(
            "InvalidStorageClass",
            "The storage class you specified is not valid.",
        )),
    }
}

pub fn missing(id: &str) -> Failure {
    Failure::new(
        if id.is_empty() {
            "NoSuchKey"
        } else {
            "NoSuchVersion"
        },
        "The specified object or version does not exist.",
    )
}

// A marker consumes one slot even when the object had no body. A deletion
// checks only the slot limit, even if an older database exceeds today's bytes.
pub fn quota(stored: i64, count: i64, object: Option<usize>) -> Result<(), Failure> {
    if count >= store::MAX_OBJECTS as i64
        || object.is_some_and(|n| {
            stored > store::MAX_STORED_BYTES as i64 - i64::try_from(n).unwrap_or(i64::MAX)
        })
    {
        return Err(Failure::new(
            "ServiceUnavailable",
            "Simulator retained-version storage limit reached.",
        ));
    }
    Ok(())
}

pub fn imported(expected: i64, actual: usize) -> Result<(), Failure> {
    if usize::try_from(expected) != Ok(actual) {
        return Err(Failure::new(
            "InternalError",
            "Legacy S3 history import was not acknowledged.",
        ));
    }
    Ok(())
}

pub fn written(actual: usize) -> Result<(), Failure> {
    if actual != 1 {
        return Err(Failure::new(
            "InternalError",
            "Multipart state write was not acknowledged.",
        ));
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn bytes_and_slots_are_independent() {
        let max = store::MAX_STORED_BYTES as i64;
        let count = store::MAX_OBJECTS as i64;
        assert!(quota(max - 1, count - 1, Some(1)).is_ok());
        assert_eq!(
            quota(max, count - 1, Some(1)).unwrap_err().code,
            "ServiceUnavailable"
        );
        assert!(quota(max + 1, count - 1, None).is_ok());
        assert_eq!(
            quota(0, count, None).unwrap_err().code,
            "ServiceUnavailable"
        );
    }

    #[test]
    fn explicit_class_overrides_default_and_type_size_is_in_bytes() {
        assert_eq!(class("STANDARD", "invalid").unwrap(), "STANDARD");
        assert_eq!(
            class("bad", "STANDARD").unwrap_err().code,
            "InvalidStorageClass"
        );
        assert_eq!(class("", "bad").unwrap_err().code, "InternalError");
        assert!(size(1024, store::MAX_OBJECT_BYTES).is_ok());
        assert_eq!(
            size(1026, store::MAX_OBJECT_BYTES + 1).unwrap_err().code,
            "InvalidArgument"
        );
        assert_eq!(
            size(0, store::MAX_OBJECT_BYTES + 1).unwrap_err().code,
            "EntityTooLarge"
        );
    }
}
