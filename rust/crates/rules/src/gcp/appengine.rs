//! App Engine administration rules after decoding the request.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ServingStatus {
    Serving,
    UserDisabled,
}

impl ServingStatus {
    /// Called after checking the application update mask and body fields.
    pub fn parse(value: &str) -> Result<Self, &'static str> {
        match value {
            "SERVING" => Ok(Self::Serving),
            "USER_DISABLED" => Ok(Self::UserDisabled),
            _ => Err("servingStatus must be SERVING or USER_DISABLED."),
        }
    }

    pub fn as_str(self) -> &'static str {
        match self {
            Self::Serving => "SERVING",
            Self::UserDisabled => "USER_DISABLED",
        }
    }
}

pub fn include_extra_data(value: &str) -> Result<(), &'static str> {
    match value {
        "" | "INCLUDE_EXTRA_DATA_UNSPECIFIED" | "INCLUDE_EXTRA_DATA_NONE" => Ok(()),
        _ => Err("includeExtraData is not supported by the local App Engine simulator."),
    }
}

pub fn page_size(raw: &str) -> Result<usize, &'static str> {
    let size = match raw {
        "" => 0,
        _ => raw
            .parse::<i64>()
            .ok()
            .filter(|n| *n >= 0)
            .ok_or("pageSize must be a non-negative integer.")?,
    };
    Ok(if size == 0 {
        50
    } else {
        size.min(1000) as usize
    })
}
