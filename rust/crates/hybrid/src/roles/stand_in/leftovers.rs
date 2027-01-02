//! The roles that an earlier simulator left behind.
use super::{ONCE, PATH, PAUSE, PURPOSE, StandIns, Task};
use crate::{
    roles::read::{ask, iam},
    stacks::{at, text_at},
};
use anyhow::{Result, ensure};

/// IAM has no region. A client has to name one.
const REGION: &str = "us-east-1";

/// The region and the stack in the description of a role. Both are empty if the role
/// was for one request.
fn task(description: &str) -> Option<(&str, &str)> {
    if description == ONCE {
        return Some((REGION, ""));
    }
    let (region, stack) = description.strip_prefix(PURPOSE)?.split_once(' ')?;
    let named = |byte: u8| byte.is_ascii_lowercase() || byte.is_ascii_digit() || byte == b'-';
    let formed = (1..=32).contains(&region.len())
        && region.bytes().all(named)
        && !stack.is_empty()
        && !stack.contains(['\t', '\n', '\u{c}', '\r', ' ']);
    formed.then_some((region, stack))
}

impl StandIns {
    /// The emulator can start after this simulator, so roles for new requests can exist
    /// by then.
    pub(super) fn take_over(&self) {
        let left = loop {
            match self.leftovers() {
                Ok(left) => break left,
                Err(_) if self.ctx.pause(PAUSE).is_ok() => {}
                Err(_) => return,
            }
        };
        for task in left {
            let once = task.stack.is_empty(); // Nothing waits for the answer to it.
            task.sent(once);
        }
    }

    fn leftovers(&self) -> Result<Vec<Task>> {
        let mut left = Vec::new();
        let mut marker = String::new();
        loop {
            let mut form = ask("ListRoles", &[("PathPrefix", PATH)]);
            if !marker.is_empty() {
                form.set("Marker", &marker);
            }
            let (roles, next) = iam(&self.emulator, &self.ctx, REGION, &form, |root| {
                let roles = at(root, "ListRolesResult>Roles>member");
                let role = |one| (text_at(one, "RoleName"), text_at(one, "Description"));
                let roles: Vec<_> = roles.into_iter().map(role).collect();
                Some((roles, text_at(root, "ListRolesResult>Marker")))
            })?;
            for (name, description) in roles {
                if name.starts_with(&*self.prefix) {
                    continue; // Its request takes care of it.
                }
                if let Some((region, stack)) = task(&description) {
                    left.push(Task {
                        owner: self.clone(),
                        name,
                        region: region.into(),
                        stack: stack.into(),
                        loan: None,
                    });
                }
            }
            if next.is_empty() {
                return Ok(left);
            }
            ensure!(next != marker, "the AWS Emulator repeats a page of roles");
            marker = next;
        }
    }
}

#[test]
fn only_a_description_of_tenka_names_a_task() {
    assert_eq!(task(ONCE), Some((REGION, "")));
    let stack = format!("{PURPOSE}eu-west-1 arn:aws:cloudformation:x");
    assert_eq!(
        task(&stack),
        Some(("eu-west-1", "arn:aws:cloudformation:x"))
    );
    for other in [
        "",
        "mine",
        PURPOSE,
        &format!("{stack} y"),
        &format!("{PURPOSE}EU x"),
    ] {
        assert_eq!(task(other), None, "{other}");
    }
}
