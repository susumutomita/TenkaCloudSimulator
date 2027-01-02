//! Validation for the Sakura disk store, after transport admission.
pub fn page(
    owner: &str,
    exercise_identity: &str,
    from: i64,
    count: i64,
) -> Result<(), &'static str> {
    if owner.is_empty() || owner != exercise_identity {
        return Err("disk owner mismatch");
    }
    // ListFromCount takes an explicit size, unlike the wire query.
    if from < 0 || !(1..=100).contains(&count) {
        return Err("invalid disk page");
    }
    Ok(())
}

pub struct StoredDisk<'a> {
    pub id: i64,
    pub generation: &'a str,
    pub name: &'a str,
    pub description: &'a str,
    pub size_mb: i64,
    pub plan_id: i64,
    pub connection: &'a str,
}

impl StoredDisk<'_> {
    pub fn validate(&self, next: i64, timestamps_ordered: bool) -> Result<(), &'static str> {
        if !(1..next).contains(&self.id)
            || self.generation.len() != 32
            || !self
                .generation
                .bytes()
                .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
            || !(1..=64).contains(&self.name.chars().count())
            || self.description.chars().count() > 512
            || self
                .name
                .chars()
                .chain(self.description.chars())
                .any(char::is_control)
            || self.size_mb != 20480
            || self.plan_id != 4
            || self.connection != "virtio"
            || !timestamps_ordered
        {
            return Err("invalid persisted disk metadata");
        }
        Ok(())
    }
}

/// A missing or zero wire count means the remaining rows. The store's
/// explicit page size remains bounded by the active disk quota.
pub fn collection_count(from: i64, count: i64) -> Option<i64> {
    if from < 0 || count < 0 {
        return None;
    }
    Some(if count == 0 { 100 } else { count.min(100) })
}
