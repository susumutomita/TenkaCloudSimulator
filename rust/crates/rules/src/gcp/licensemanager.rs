//! Regional License Manager decisions over decoded fields. The adapter supplies
//! canonical resource names, enrolled product IDs and validated UTC months.
use alloc::collections::{BTreeMap, BTreeSet};
use alloc::string::String;

pub const PER_USER: &str = "LICENSE_TYPE_PER_MONTH_PER_USER";
pub type Labels = BTreeMap<String, String>;
type InvalidArgument = &'static str;

#[derive(Clone, Default)]
pub struct Input {
    pub name: Option<String>,
    pub display_name: Option<String>,
    pub product: Option<String>,
    pub license_type: Option<String>,
    pub current: Option<i64>,
    pub next: Option<i64>,
    pub labels: Option<Labels>,
}

fn label_byte(b: u8) -> bool {
    b.is_ascii_lowercase() || b.is_ascii_digit() || matches!(b, b'_' | b'-')
}

/// Run after decoding (including numeric enum normalization), before mutation.
pub struct Validated(Input);

impl TryFrom<Input> for Validated {
    type Error = InvalidArgument;

    fn try_from(v: Input) -> Result<Self, Self::Error> {
        if v.display_name
            .as_ref()
            .is_some_and(|s| s.trim().is_empty() || s.chars().count() > 128)
        {
            return Err("displayName must contain 1 to 128 characters.");
        }
        if v.license_type.as_deref().is_some_and(|t| t != PER_USER) {
            return Err("Only per-month, per-user license counts are supported.");
        }
        for count in [v.current, v.next].into_iter().flatten() {
            if !(1..=5000).contains(&count) {
                return Err("The license count must be between 1 and 5000.");
            }
        }
        for (key, value) in v.labels.iter().flatten() {
            if !key.as_bytes().first().is_some_and(u8::is_ascii_lowercase)
                || key.len() > 63
                || value.len() > 63
                || !key.bytes().chain(value.bytes()).all(label_byte)
            {
                return Err("Invalid label key or value.");
            }
        }
        Ok(Self(v))
    }
}

/// Mutable fields only. The stored product and resource name remain immutable.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Fields {
    pub display_name: String,
    pub labels: Labels,
    pub current: i64,
    pub next: i64,
}

impl Validated {
    pub fn create(
        self,
        scope: &str,
        name: &str,
        enrolled: &[String],
    ) -> Result<(String, Fields), InvalidArgument> {
        let v = self.0;
        if v.name.as_deref().is_some_and(|n| n != name) {
            return Err("The supplied configuration name must match the requested resource.");
        }
        const REQUIRED: &str = "Create requires a displayName, product, licenseType and equal initial current and next license counts.";
        let (Some(display_name), Some(product), Some(_), Some(current), Some(next)) =
            (v.display_name, v.product, v.license_type, v.current, v.next)
        else {
            return Err(REQUIRED);
        };
        if current != next {
            return Err(REQUIRED);
        }
        let id = product
            .strip_prefix(scope)
            .and_then(|s| s.strip_prefix("/products/"));
        if !id.is_some_and(|id| enrolled.iter().any(|item| item == id)) {
            return Err("The product must be enrolled in this local project and region.");
        }
        let fields = Fields {
            display_name,
            labels: v.labels.unwrap_or_default(),
            current,
            next,
        };
        Ok((product, fields))
    }

    pub fn update(
        self,
        name: &str,
        product: &str,
        mut fields: Fields,
        mask: &str,
    ) -> Result<Fields, InvalidArgument> {
        let v = self.0;
        if v.name.as_deref().is_some_and(|n| n != name) {
            return Err("The resource name must match the request path.");
        }
        // Both the stored configuration and validated input only support PER_USER.
        if v.product.as_deref().is_some_and(|p| p != product) {
            return Err("The product and license type are immutable.");
        }
        let mask = if matches!(mask, "" | "*") {
            if v.display_name.is_none()
                || v.product.is_none()
                || v.license_type.is_none()
                || v.current.is_none()
                || v.next.is_none()
            {
                return Err("Supply all writable configuration fields for a full update.");
            }
            "displayName,labels,currentBillingInfo,nextBillingInfo"
        } else {
            mask
        };
        let mut seen = BTreeSet::new();
        for path in mask.split(',') {
            if !seen.insert(path) {
                return Err("The update mask repeats a field.");
            }
            match path {
                "displayName" => {
                    fields.display_name = v
                        .display_name
                        .clone()
                        .ok_or("displayName is required by the mask.")?;
                }
                "labels" => fields.labels = v.labels.clone().unwrap_or_default(),
                "currentBillingInfo" | "currentBillingInfo.userCountBilling.userCount" => {
                    fields.current = v
                        .current
                        .filter(|&count| count >= fields.current)
                        .ok_or("Current license counts cannot decrease within a month.")?;
                }
                "nextBillingInfo" | "nextBillingInfo.userCountBilling.userCount" => {
                    fields.next = v.next.ok_or("The next count is required by the mask.")?;
                }
                _ => return Err("The update mask contains an unsupported or immutable field."),
            }
        }
        fields.current = fields.current.max(fields.next);
        Ok(fields)
    }
}

impl Fields {
    /// Project a live row before reading or updating it. Leave receipts unchanged.
    pub fn project(mut self, stored_month: (i32, u8), utc_month: (i32, u8)) -> Self {
        if utc_month > stored_month {
            self.current = self.next;
        }
        self
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn count_limits_and_month_projection() -> Result<(), InvalidArgument> {
        let scope = "projects/local/locations/us-east1";
        let name = "projects/local/locations/us-east1/configurations/sample";
        let input = |count| Input {
            display_name: Some("Example".into()),
            product: Some("projects/local/locations/us-east1/products/demo".into()),
            license_type: Some(PER_USER.into()),
            current: Some(count),
            next: Some(count),
            ..Input::default()
        };
        for count in [0, 5001] {
            assert!(Validated::try_from(input(count)).is_err());
        }
        let (product, initial) =
            Validated::try_from(input(5000))?.create(scope, name, &["demo".into()])?;
        let lower = Validated::try_from(input(3))?;
        assert!(
            lower
                .update(name, &product, initial.clone(), "currentBillingInfo")
                .is_err()
        );
        let scheduled =
            Validated::try_from(input(3))?.update(name, &product, initial, "nextBillingInfo")?;
        assert_eq!((scheduled.current, scheduled.next), (5000, 3));
        let projected = scheduled.project((2026, 12), (2027, 1));
        assert_eq!(projected.current, 3);
        let raised = Validated::try_from(input(12))?.update(
            name,
            &product,
            projected,
            "nextBillingInfo.userCountBilling.userCount",
        )?;
        assert_eq!((raised.current, raised.next), (12, 12));
        Ok(())
    }
}
