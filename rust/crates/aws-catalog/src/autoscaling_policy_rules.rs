//! Policy arithmetic uses only validated group and policy values.
use super::{Result, invalid};

#[derive(Clone, Copy)]
pub(super) enum Adjustment {
    Change,
    Exact,
    Percent,
}
impl Adjustment {
    pub(super) fn validate(self, n: i64) -> Result<()> {
        if !(-2147483647..=2147483647).contains(&n) {
            return Err(invalid(
                "ScalingAdjustment must be from -2147483647 to 2147483647.",
            ));
        }
        if matches!(self, Self::Exact) && n < 0 {
            return Err(invalid(
                "For ExactCapacity, ScalingAdjustment must be a non-negative value.",
            ));
        }
        Ok(())
    }
    pub(super) fn target(self, desired: i64, delta: i64, minimum: i64) -> i64 {
        match self {
            Self::Exact => delta,
            Self::Change => desired + delta,
            Self::Percent => {
                // Inputs are bounded by signed 32-bit magnitudes.
                let product = desired * delta;
                let magnitude = (product.abs() / 100)
                    .max(i64::from(product != 0))
                    .max(minimum);
                desired + delta.signum() * magnitude
            }
        }
    }
}

pub(super) struct Step {
    pub lower: Option<f64>,
    pub upper: Option<f64>,
    pub delta: i64,
}
pub(super) fn validate_steps(steps: &mut [Step], adjustment: Adjustment) -> Result<()> {
    if steps.is_empty() {
        return Err(invalid(
            "StepAdjustments is required if the policy type is StepScaling.",
        ));
    }
    // The decoder supplies finite numbers. Preserve input order for ties.
    steps.sort_by(|a, b| a.lower.partial_cmp(&b.lower).unwrap());
    for s in steps.iter() {
        adjustment.validate(s.delta)?;
    }
    for (i, s) in steps.iter().enumerate() {
        match (s.lower, s.upper) {
            (None, None) => {
                return Err(invalid(
                    "The upper and lower bound can't be null in the same step adjustment.",
                ));
            }
            (Some(l), Some(u)) if u <= l => {
                return Err(invalid(
                    "The upper bound of a step adjustment must be greater than its lower bound.",
                ));
            }
            _ => {}
        }
        if i == 0 {
            continue;
        }
        let l = s
            .lower
            .ok_or_else(|| invalid("At most one step adjustment can have a null lower bound."))?;
        let u=steps[i-1].upper.ok_or_else(||invalid("At most one step adjustment can have a null upper bound, and the ranges of step adjustments can't overlap."))?;
        if u != l {
            return Err(invalid(
                "The ranges of step adjustments can't overlap or have a gap.",
            ));
        }
    }
    for s in steps.iter() {
        if s.lower.is_some_and(|l| l < 0.) && steps[0].lower.is_some() {
            return Err(invalid(
                "If one step adjustment has a negative lower bound, there must be a step adjustment with a null lower bound.",
            ));
        }
        if s.upper.is_some_and(|u| u > 0.) && steps[steps.len() - 1].upper.is_some() {
            return Err(invalid(
                "If one step adjustment has a positive upper bound, there must be a step adjustment with a null upper bound.",
            ));
        }
    }
    Ok(())
}

pub(super) fn select(steps: &[Step], difference: f64) -> Option<i64> {
    // At zero Go prefers the positive interval and falls back to the negative one.
    let above = steps.iter().find(|s| {
        difference >= 0.
            && s.lower.is_none_or(|l| l <= difference)
            && s.upper.is_none_or(|u| difference < u)
    });
    above
        .or_else(|| {
            steps.iter().find(|s| {
                difference <= 0.
                    && s.lower.is_none_or(|l| l < difference)
                    && s.upper.is_none_or(|u| difference <= u)
            })
        })
        .map(|s| s.delta)
}
