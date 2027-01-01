//! The settings of earlier starts. The emulator loses everything when it ends, but
//! an AWS account does not. Each setting is read back from the emulator after a
//! change, so that what is kept is what the emulator accepted.
use super::{
    account::{Account, give, present_parameter, present_subscription},
    files::SettingFiles,
    setting::{Lack, Meant, Outcome, Setting, Unlike, changes, is_final, meant, public_failure},
};
use crate::{
    Reply,
    clock::Ctx,
    forward::admit::CALL,
    gate::{Busy, Gate, Place},
    ports::Settings,
    say,
    sign::Signature,
};
use anyhow::{Result, anyhow};
use serde_json::{Value, json};
use std::{
    collections::{BTreeMap, BTreeSet},
    sync::{Arc, Mutex, MutexGuard, PoisonError},
    time::Duration,
};
use tenka_sim_rules::sdk::OPERATOR;

pub const SETTING_CALL: Duration = Duration::from_secs(10);

/// What is known of the settings. Only who has the turn reads or changes it.
#[derive(Default)]
pub struct State {
    pub kept: BTreeMap<String, Setting>,
    /// The kept ones that the emulator does not have.
    pub lacking: BTreeMap<String, Lack>,
    /// The operator's first PutParameter takes the place of a parameter that only an
    /// earlier start has set, even without Overwrite. This has these parameters
    /// until something changes them.
    pub returned: BTreeSet<String>,
    /// The values that the emulator can have got after the copy, because nobody could
    /// read them back.
    pub unread: BTreeMap<String, Vec<String>>,
}

pub struct Kept {
    account: Arc<dyn Account>,
    files: SettingFiles,
    yields: bool,
    pub(super) waits: super::restore::Waits,
    /// Closed while a setting is read and written.
    turn: Gate,
    state: Mutex<State>,
}

/// The state, for whoever has the turn.
pub struct Turn<'a> {
    pub state: MutexGuard<'a, State>,
    _place: Place,
}

fn unread<'a>(state: &'a State, id: &str) -> &'a [String] {
    state.unread.get(id).map_or(&[], Vec::as_slice)
}

/// A wait or a call that the caller's leave does not end.
fn alone(limit: Duration) -> Ctx {
    Ctx::lasting(limit)
}

impl Kept {
    pub fn new(
        account: Arc<dyn Account>,
        files: SettingFiles,
        yields: bool,
        waits: super::restore::Waits,
        state: State,
    ) -> Self {
        Self {
            account,
            files,
            yields,
            waits,
            turn: Gate::default(),
            state: Mutex::new(state),
        }
    }

    /// Waits for whoever reads and writes a setting. The emulator can take long for a
    /// change, and the end of the simulator must not wait for it.
    pub fn enter(&self, ctx: &Ctx) -> Result<Turn<'_>, Busy> {
        let place = self.turn.write(ctx)?;
        Ok(Turn {
            state: self.state.lock().unwrap_or_else(PoisonError::into_inner),
            _place: place,
        })
    }

    /// The setting of an ID for a message.
    pub(super) fn describe(&self, ctx: &Ctx, id: &str) -> String {
        let turn = self.enter(&ctx.within(SETTING_CALL));
        let named = turn
            .ok()
            .and_then(|turn| turn.state.kept.get(id).map(ToString::to_string));
        named.unwrap_or_else(|| "a setting".into())
    }

    /// Creates one setting that the emulator still lacks. A request can have changed
    /// or deleted the setting since the start.
    pub(super) fn add(&self, ctx: &Ctx, id: &str) -> Result<()> {
        let ctx = &ctx.within(SETTING_CALL);
        let mut turn = self.enter(ctx)?;
        let state = &mut *turn.state;
        let owed = state.lacking.get(id) == Some(&Lack::Owed);
        let Some(setting) = state.kept.get(id).filter(|_| owed).cloned() else {
            return Ok(());
        };
        match give(&*self.account, ctx, &setting, unread(state, id)) {
            Ok(()) => {
                state.lacking.remove(id);
                if setting.is_parameter() {
                    state.returned.insert(id.into());
                }
            }
            Err(error) => refuse(state, &setting, error)?,
        }
        Ok(())
    }

    /// Gives the emulator the settings that somebody is about to change. It can have
    /// lost them, for example in a start of its own. Without them, a role that creates
    /// a parameter only if it is missing would replace the operator's value. The result
    /// has the settings that the request then really changes.
    fn ensure(&self, state: &mut State, settings: Vec<Setting>) -> Result<Vec<Setting>> {
        let ctx = &alone(SETTING_CALL);
        let mut present = Vec::new();
        for setting in settings {
            let id = setting.id();
            if state.lacking.get(&id) == Some(&Lack::Refused) {
                continue;
            }
            match give(&*self.account, ctx, &setting, unread(state, &id)) {
                Ok(()) => {
                    state.lacking.remove(&id);
                    present.push(setting);
                }
                Err(error) => refuse(state, &setting, error)?,
            }
        }
        Ok(present)
    }

    /// Has the settings for itself until the copy is right, so neither a restoration
    /// nor another change comes in between. Only an operator who sets or deletes a
    /// setting decides about it without the kept one.
    fn change(
        &self,
        signature: &Signature,
        target: &str,
        body: &[u8],
        send: &dyn Fn() -> Result<Reply>,
    ) -> Result<Reply> {
        let wait = &alone(CALL);
        let mut turn = self.enter(wait)?;
        let state = &mut *turn.state;
        let replaced = self.give_way(wait, state, signature, target, body);
        let Meant {
            kept: mut changed,
            created,
            mut outcome,
        } = meant(state.kept.values(), signature, target, body);
        if !outcome.operator || outcome.tags {
            changed = self.ensure(state, changed)?;
        }
        if outcome.operator && !outcome.deletion {
            changed.extend(created);
        }
        let answer = send();
        outcome.status = answer.as_ref().ok().map(|reply| reply.status().as_u16());
        if let Some(old) = replaced.filter(|_| !outcome.good()) {
            // If the new value has arrived although the answer is lost, the emulator
            // refuses the old one. A client repeats such a request by itself. The
            // request can have taken longer than `wait`.
            let input = Value::Object(old.parameter.clone());
            let (ctx, put) = (&alone(SETTING_CALL), "PutParameter");
            if let Err(error) = self.account.call(ctx, &old.region, "ssm", put, &input) {
                say(format_args!(
                    "{old} did not come back after a request to replace it: {}",
                    public_failure(&error)
                ));
            }
        }
        if outcome.good() && !outcome.tags {
            for one in &changed {
                if !outcome.deletion || outcome.deleted(one) {
                    state.returned.remove(&one.id());
                }
            }
        }
        self.follow(state, changed, &outcome);
        answer
    }

    /// Removes a parameter of an earlier start before the operator creates it again,
    /// and returns it. See `State::returned`.
    fn give_way(
        &self,
        ctx: &Ctx,
        state: &State,
        signature: &Signature,
        target: &str,
        body: &[u8],
    ) -> Option<Setting> {
        if !self.yields
            || signature.key != OPERATOR
            || signature.service != "ssm"
            || !target.ends_with(".PutParameter")
        {
            return None;
        }
        let asked = super::setting::Asked::read(body)?;
        let region = &signature.region;
        let id = Setting::named_parameter(region, &asked.name).id();
        let old = state.kept.get(&id)?;
        if !state.returned.contains(&id) || asked.overwrite {
            return None;
        }
        let input = json!({"Name": asked.name});
        self.account
            .call(ctx, region, "ssm", "DeleteParameter", &input)
            .is_ok()
            .then(|| old.clone())
    }

    /// Keeps what a request has changed in the emulator. The operator adds settings.
    /// A role only changes or removes the ones that are already kept: its own
    /// parameters come back with the stack or the program that makes them.
    fn follow(&self, state: &mut State, changed: Vec<Setting>, outcome: &Outcome) {
        if outcome.leaves_all() {
            return;
        }
        let ctx = &alone(SETTING_CALL);
        for setting in changed {
            self.update(ctx, state, &setting, outcome);
        }
    }

    /// Makes the copy of a setting equal to what the emulator has. The setting itself
    /// is complete, whatever happens to its copy. Without a new copy, the next change
    /// still has to find the setting.
    fn update(&self, ctx: &Ctx, state: &mut State, setting: &Setting, outcome: &Outcome) {
        let Err(error) = self.read_back(ctx, state, setting, outcome) else {
            return;
        };
        say(format_args!(
            "the next start will not have the change to {setting}: {}",
            public_failure(&error)
        ));
        if outcome.value.is_empty() {
            return;
        }
        let id = setting.id();
        if outcome.good() {
            state.unread.remove(&id);
            state.lacking.remove(&id);
        } else if state.lacking.get(&id) == Some(&Lack::Refused) {
            state.lacking.remove(&id); // The next change asks again. An owed setting stays owed.
        }
        let values = state.unread.entry(id).or_default();
        values.push(outcome.value.clone());
    }

    /// Removes the copy of a missing setting only if a request deleted it. The emulator
    /// can lose one in other ways, such as a start of its own. What a deletion leaves
    /// in the emulator is no news: it can be another parameter. After a deletion that
    /// succeeded, even what has the name now is another one.
    fn read_back(
        &self,
        ctx: &Ctx,
        state: &mut State,
        setting: &Setting,
        outcome: &Outcome,
    ) -> Result<()> {
        let account = &*self.account;
        let present = if outcome.deleted(setting) {
            Err(anyhow!(Unlike::Missing))
        } else if setting.is_parameter() {
            present_parameter(account, ctx, setting)
        } else {
            present_subscription(account, ctx, setting).map(|()| (setting.clone(), true))
        };
        if let Ok((one, true)) = &present
            && one.is_parameter()
            && !state.kept.contains_key(&one.id())
        {
            let stack = account.stack_of(ctx, one);
            if !stack.is_empty() {
                say(format_args!(
                    "the next start will not have the change to {one}: the stack {stack:?} creates it again"
                ));
                return Ok(());
            }
        }
        let missing = |error: &anyhow::Error| error.downcast_ref() == Some(&Unlike::Missing);
        let (one, present) = match present {
            Err(error) if missing(&error) && outcome.ends_missing() => (setting.clone(), false),
            Err(error) => return Err(error),
            Ok(_) if outcome.deletion => return Ok(()),
            Ok(found) => found,
        };
        let id = one.id();
        if present {
            self.files.write(&one)?;
            state.kept.insert(id.clone(), one);
        } else {
            self.files.remove(&one)?;
            state.kept.remove(&id);
        }
        state.lacking.remove(&id);
        state.unread.remove(&id);
        Ok(())
    }
}

/// Gives a setting up if another attempt has the same end.
fn refuse(state: &mut State, setting: &Setting, error: anyhow::Error) -> Result<()> {
    if error.downcast_ref() != Some(&Unlike::Another) && !is_final(&error) {
        return Err(error);
    }
    state.lacking.insert(setting.id(), Lack::Refused);
    say(format_args!(
        "the AWS Emulator does not take {setting} of an earlier start: {}",
        public_failure(&error)
    ));
    Ok(())
}

impl Settings for Kept {
    fn changes(&self, service: &str, target: &str) -> bool {
        changes(service, target)
    }

    /// A change waits for the settings of earlier starts without its caller, too: it
    /// would take the place of a setting that is still missing.
    fn through(
        &self,
        ctx: &Ctx,
        signature: &Signature,
        target: &str,
        body: &[u8],
        send: &dyn Fn() -> Result<Reply>,
    ) -> Result<Reply> {
        if !changes(&signature.service, target) {
            self.waits.wait(ctx);
            return send();
        }
        self.waits.wait(&alone(CALL));
        self.change(signature, target, body, send)
    }
}
