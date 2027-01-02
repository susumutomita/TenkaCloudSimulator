//! The emulator tells its policy engine nothing about most requests that CloudFormation
//! makes for a role, so no statement with a condition applies to them. Tenka knows the
//! template, the parameters and the tags. It evaluates the conditions with them, and
//! states a statement that applies without its condition.
//!
//! One statement can apply to one resource of the stack and not to another. A statement
//! without a condition would apply to both. So it is stated only if that changes no
//! decision. Everything here takes values and returns values. The policy simulation of
//! the emulator evaluates a condition.
mod names;
mod operations;
mod requests;
pub mod settle;
pub mod stack;
pub mod statement;
#[cfg(test)]
mod tests;
mod verbs;
pub mod view;
