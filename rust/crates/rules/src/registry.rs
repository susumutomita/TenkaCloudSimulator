//! Provider names and the single literal routing boundary.

pub const PREFIX: &str = "/_simulator/providers/";

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum RegistrationError {
    Invalid,
    Duplicate,
}

fn valid_name(name: &str) -> bool {
    let Some((first, rest)) = name.as_bytes().split_first() else {
        return false;
    };
    first.is_ascii_lowercase()
        && rest.len() <= 31
        && rest
            .iter()
            .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || *c == b'-')
}

pub fn registration(name: &str, exists: bool) -> Result<(), RegistrationError> {
    if !valid_name(name) {
        return Err(RegistrationError::Invalid);
    }
    if exists {
        return Err(RegistrationError::Duplicate);
    }
    Ok(())
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Route<'a> {
    Default,
    Provider {
        name: &'a str,
        escaped_tail: &'a str,
        decoded_tail: &'a [u8],
    },
    Reject,
}

/// The prefix is recognized on the decoded path. Its spelling and the entire
/// provider segment must also be literal in the escaped path.
pub fn route<'a>(escaped: &'a str, decoded: &'a [u8]) -> Route<'a> {
    let Some(rest) = decoded.strip_prefix(PREFIX.as_bytes()) else {
        return Route::Default;
    };
    let Some(raw) = escaped.strip_prefix(PREFIX) else {
        return Route::Reject;
    };
    let (name, escaped_tail) = raw.split_at(raw.find('/').unwrap_or(raw.len()));
    if !valid_name(name) {
        return Route::Reject;
    }
    let Some(decoded_tail) = rest.strip_prefix(name.as_bytes()) else {
        return Route::Reject;
    };
    if escaped_tail.is_empty() && decoded_tail.is_empty() {
        return Route::Provider {
            name,
            escaped_tail: "/",
            decoded_tail: b"/",
        };
    }
    if escaped_tail.is_empty() || !decoded_tail.starts_with(b"/") {
        return Route::Reject;
    }
    Route::Provider {
        name,
        escaped_tail,
        decoded_tail,
    }
}
