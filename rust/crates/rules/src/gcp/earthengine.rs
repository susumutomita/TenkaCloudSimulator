//! Earth Engine folder inventory decisions. The adapter owns project-scoped
//! lookups, page token encoding and the transaction that enforces the quota.

pub const MAX_ASSETS: usize = 1000;
pub const MAX_STORED: i64 = 32 << 20;

#[derive(Debug, PartialEq, Eq)]
pub enum Error {
    Invalid(&'static str),
    Unimplemented(&'static str),
    FailedPrecondition(&'static str),
    ResourceExhausted(&'static str),
}

pub fn valid_path(path: &str) -> bool {
    path.len() <= 500
        && path.split('/').all(|part| {
            (1..=100).contains(&part.len())
                && part
                    .bytes()
                    .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_'))
        })
}

/// Return the parent to load after the adapter checks that the new path
/// is vacant. The empty parent is the project's implicit root folder.
pub fn folder_parent<'a>(
    kind: &str,
    overwrite: Option<&str>,
    path: &'a str,
) -> Result<&'a str, Error> {
    match kind {
        "IMAGE" => {
            return Err(Error::Unimplemented(
                "An image asset is made with image:import, from a GeoTIFF object of Cloud Storage.",
            ));
        }
        "FOLDER" => {}
        _ => {
            return Err(Error::Unimplemented(
                "The simulator creates only assets of the type FOLDER with this method.",
            ));
        }
    }
    if !matches!(overwrite, None | Some("false")) {
        return Err(Error::Invalid(
            "overwrite applies to image assets, and this method of the simulator creates folders.",
        ));
    }
    if !valid_path(path) {
        return Err(Error::Invalid(
            "assetId must have parts of 1 to 100 letters, digits, hyphens and underscores, separated by /, with at most 500 bytes.",
        ));
    }
    Ok(path.rsplit_once('/').map_or("", |(parent, _)| parent))
}

/// Validate before decoding the token or loading the folder. Every accepted
/// view returns BASIC entries, even when the caller requests FULL.
pub fn list_size(view: &str, page_size: &str) -> Result<usize, Error> {
    if !matches!(
        view,
        "" | "EARTH_ENGINE_ASSET_VIEW_UNSPECIFIED" | "FULL" | "BASIC"
    ) {
        return Err(Error::Invalid("view must be FULL or BASIC."));
    }
    if page_size.is_empty() {
        return Ok(MAX_ASSETS);
    }
    match page_size.parse::<isize>() {
        Ok(0) => Ok(MAX_ASSETS),
        Ok(n) if n > 0 => Ok(MAX_ASSETS.min(n as usize)),
        _ => Err(Error::Invalid(
            "pageSize must be a whole number that is not negative.",
        )),
    }
}

/// An empty folder can be deleted. The adapter still checks the affected
/// row count to distinguish a missing asset from a successful deletion.
pub fn check_delete(path: &str, has_children: bool) -> Result<(), Error> {
    if path.is_empty() {
        return Err(Error::Invalid("The root folder cannot be deleted."));
    }
    if has_children {
        return Err(Error::FailedPrecondition(
            "The folder is not empty. Delete its assets first.",
        ));
    }
    Ok(())
}

/// Use totals after the write, before committing the transaction.
pub fn check_usage(count: usize, bytes: i64) -> Result<(), Error> {
    if count > MAX_ASSETS || bytes > MAX_STORED {
        return Err(Error::ResourceExhausted(
            "The project may store 1000 assets and 33554432 bytes in the simulator. Delete an asset first.",
        ));
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn inventory_limits_are_inclusive() {
        let segment = "a".repeat(100);
        let path = [&segment[..], &segment, &segment, &segment, &segment[..96]].join("/");
        assert_eq!(folder_parent("FOLDER", None, &path), Ok(&path[..403]));
        assert!(!valid_path(&(path + "b")));
        assert!(!valid_path(&(segment + "a")));
        assert_eq!(check_usage(1000, 33_554_432), Ok(()));
        assert!(check_usage(1001, 0).is_err());
        assert!(check_usage(1, 33_554_433).is_err());
    }
}
