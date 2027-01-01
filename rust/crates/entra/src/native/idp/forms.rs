//! The open sign-in forms of a directory and the codes that they accept. A form
//! keeps accepting the codes that were current since it was opened, so that
//! sign-ins at the same time do not disturb each other.
use super::{
    Publish,
    address::Destination,
    member::{PERIOD, Secret, one_time},
    message::Asked,
    moment::{Nanos, SECOND},
    page::Step,
    secret::{Digest, digest, folded, opaque, same},
};
use crate::Host;
use http::StatusCode;
use std::collections::BTreeMap;

pub const LIFE: Nanos = 5 * 60 * SECOND;
const MOST: usize = 64;
const MOST_ATTEMPTS: usize = 6;

/// The names of the fields after the code are those of the pages at
/// login.microsoftonline.com, which programs look for.
pub const FIELDS: &[&str] = &["code", "loginfmt", "passwd", "otc"];

#[derive(Clone)]
pub struct Form {
    pub asked: Asked,
    pub relay: Option<String>,
    pub app_id: String,
    pub name: String,
    pub to: Destination,
    pub browser: Digest,
    /// What the form waits for, or nothing on the first page.
    pub step: Option<Step>,
}

struct Open {
    form: Form,
    /// The place among all forms.
    order: u64,
    /// The number of the code that was current when it opened.
    from: u64,
    attempts: usize,
    expires: Nanos,
}

#[derive(Default)]
pub struct Forms {
    pub closed: bool,
    /// By their numbers. The last one is the current code.
    codes: BTreeMap<u64, Digest>,
    /// The current code is used up, but the next one did not reach its file.
    used: bool,
    opened: u64,
    open: BTreeMap<String, Open>,
}

/// What the user of a directory signs in with.
pub struct Credentials<'a> {
    pub email: &'a str,
    pub password: &'a str,
    pub secret: &'a Secret,
}

/// What one answer does to a form.
pub enum Redeemed {
    /// The form is used up, and so is the login code if that was the answer.
    Done(Form),
    /// The form waits for its next field, or for another value of this one.
    Waits {
        form: Form,
        wrong: bool,
    },
    /// There is no such form, or no longer.
    Lost,
    Refused(StatusCode),
}

enum Answered {
    Wrong,
    Next(Step),
    Right,
}

impl Forms {
    pub fn close(&mut self) {
        *self = Self {
            closed: true,
            ..Self::default()
        };
    }

    /// Replaces the login code.
    pub fn rotate(&mut self, publish: &Publish, host: &Host) -> Result<(), String> {
        let code = opaque(host)?;
        self.used = !publish(&code);
        if self.used {
            return Err("could not publish a login code".into());
        }
        self.codes.insert(self.current() + 1, digest(&code));
        Ok(())
    }

    fn current(&self) -> u64 {
        self.codes.last_key_value().map_or(0, |(number, _)| *number)
    }

    /// Drops the forms that expired, and the codes that no form accepts.
    pub fn clean(&mut self, now: Nanos) {
        self.open.retain(|_, open| now < open.expires);
        let oldest = self.open.values().map(|open| open.from).min();
        let current = self.current();
        self.codes = self.codes.split_off(&oldest.unwrap_or(current));
    }

    pub fn flows(&self) -> impl Iterator<Item = &String> {
        self.open.keys()
    }

    /// Opens a form. The oldest one makes room for it when there are too many.
    /// No form opens on a used code.
    pub fn open(
        &mut self,
        flow: String,
        form: Form,
        now: Nanos,
        publish: &Publish,
        host: &Host,
    ) -> Result<(), String> {
        if self.used {
            self.rotate(publish, host)?;
        }
        if self.open.len() >= MOST {
            let oldest = self.open.iter().min_by_key(|(_, open)| open.order);
            if let Some(flow) = oldest.map(|(flow, _)| flow.clone()) {
                self.open.remove(&flow);
            }
        }
        self.opened += 1;
        let open = Open {
            form,
            order: self.opened,
            from: self.current(),
            attempts: 0,
            expires: now + LIFE,
        };
        self.open.insert(flow, open);
        Ok(())
    }

    /// Gives a form one answer. `browser` is the value of its cookie.
    pub fn redeem(
        &mut self,
        (flow, field, value): (&str, &str, &[u8]),
        browser: &str,
        user: &Credentials,
        now: Nanos,
    ) -> Result<Redeemed, String> {
        let Some(open) = self.open.get_mut(flow) else {
            return Ok(Redeemed::Lost);
        };
        if !same(&digest(browser), &open.form.browser) {
            return Ok(Redeemed::Lost);
        }
        let codes = self.codes.range(open.from..).map(|(_, code)| code);
        match answered(open.form.step, field, value, codes, user, now)? {
            Answered::Wrong => {
                open.attempts += 1;
                if open.attempts >= MOST_ATTEMPTS {
                    self.open.remove(flow);
                    return Ok(Redeemed::Lost);
                }
                Ok(Redeemed::Waits {
                    form: open.form.clone(),
                    wrong: true,
                })
            }
            Answered::Next(step) => {
                open.form.step = Some(step);
                Ok(Redeemed::Waits {
                    form: open.form.clone(),
                    wrong: false,
                })
            }
            Answered::Right => {
                let done = self.open.remove(flow).map(|open| open.form);
                Ok(done.map_or(Redeemed::Lost, Redeemed::Done))
            }
        }
    }
}

fn answered<'a>(
    step: Option<Step>,
    field: &str,
    value: &[u8],
    codes: impl Iterator<Item = &'a Digest>,
    user: &Credentials,
    now: Nanos,
) -> Result<Answered, String> {
    let one_of = |found: bool, then| if found { then } else { Answered::Wrong };
    Ok(match (field, step) {
        ("code", None) => {
            let value = digest(value);
            let found = codes.fold(false, |found, code| found | same(&value, code));
            one_of(found, Answered::Right)
        }
        ("loginfmt", None) => {
            let found = std::str::from_utf8(value).is_ok_and(|v| folded(v) == folded(user.email));
            one_of(found, Answered::Next(Step::Password))
        }
        ("passwd", Some(Step::Password)) => {
            let found = same(value, user.password.as_bytes());
            one_of(found, Answered::Next(Step::OneTime))
        }
        ("otc", Some(Step::OneTime)) => {
            // The clocks of the two sides can be a little apart, and a person
            // needs time to type: RFC 6238 permits the neighbouring periods.
            let period = now.div_euclid(SECOND * PERIOD);
            let period = i64::try_from(period).map_err(|e| e.to_string())?;
            let mut found = false;
            for period in period - 1..=period + 1 {
                let code = one_time(user.secret, period).map_err(|e| e.to_string())?;
                found |= same(value, code.as_bytes());
            }
            one_of(found, Answered::Right)
        }
        _ => Answered::Wrong,
    })
}
