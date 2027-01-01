//! How a transaction changes the accounts. The state is read through [State];
//! what changed is returned, and the caller stores it.
use super::account::{
    ACCOUNT_MANAGER, Account, CLEARINGHOUSE, CURRENCY, CURRENCY_OPERATOR, INSTANT,
    PLATFORM_OPERATOR, RECEIVER, Record, TOKEN_MANAGER, USER, add,
};
use super::wire::{Action, Body, Transaction, named};
use super::{hex, key};
use crate::front::{
    Fault, Result, exhausted, exists, fault, missing, precondition as failed, wrong,
};
use crate::text::quote;
use sha2::{Digest, Sha256};
use std::collections::BTreeMap;

// Bounds of one ledger. Every version of an account is kept, because a query may
// ask for the state of an earlier round.
pub const MAX_ACCOUNTS: i64 = 1000;
pub const MAX_TRANSACTIONS: i64 = 5000;
/// Of one currency. It bounds the pairs that owe each other.
pub const MAX_TOKEN_MANAGERS: i64 = 10;

pub trait State {
    /// The latest version of an account or a currency.
    fn account(&self, id: &str) -> Result<Option<Account>>;
    /// The PEM text of a key.
    fn key(&self, id: &str) -> Result<Vec<u8>>;
}

/// The latest round and the number of the accounts.
#[derive(Clone, Copy)]
pub struct Position {
    pub round: i64,
    pub accounts: i64,
}

/// What a finalized transaction leaves behind.
pub struct Outcome {
    pub position: Position,
    /// The new versions, by their IDs.
    pub accounts: Vec<(String, Account)>,
    pub keys: BTreeMap<String, Vec<u8>>,
    pub record: Record,
}

fn denied(message: impl Into<String>) -> Fault {
    fault(403, "PERMISSION_DENIED", message)
}
fn unknown(id: &str) -> Fault {
    let mut name = String::new();
    for c in quote(id).chars() {
        match c {
            '\0'..='\x7f' => name.push(c),
            '\u{80}'..='\u{ffff}' => name.push_str(&format!("\\u{:04x}", u32::from(c))),
            _ => name.push_str(&format!("\\U{:08x}", u32::from(c))),
        }
    }
    missing(format!("The account {name} does not exist."))
}
fn active(sender: &Account) -> Result<()> {
    if sender.inactive {
        return Err(failed("The sender is not active."));
    }
    Ok(())
}

/// Names a key by its digest. An account has many versions, which would
/// otherwise all repeat its keys.
pub fn key_id(key: &[u8]) -> String {
    hex(&Sha256::digest(key))
}

/// Runs a transaction in a round of its own. An error means that the ledger did
/// not accept it and nothing changes. A transaction that it accepts but cannot
/// carry out changes only the sequence number of the sender.
pub fn run(
    state: &dyn State,
    start: Position,
    digest: &str,
    t: &Transaction<'_>,
    now: String,
) -> Result<Outcome> {
    let mut x = Execution::begin(state, start, digest);
    x.verify(t)?;
    let next = x.load(&t.sender)?.sequence;
    if t.sequence != next {
        return Err(failed(format!(
            "The next sequence number of the sender is {next}."
        )));
    }
    // The first round is that of the operator's key.
    if x.position.round > MAX_TRANSACTIONS + 1 {
        return Err(exhausted(format!(
            "The local ledger keeps at most {MAX_TRANSACTIONS} transactions."
        )));
    }
    let (mut status, mut message) = ("OK", String::new());
    match x.all(t) {
        Ok(()) => {}
        Err(Fault::Refused(refusal)) => {
            (status, message) = (refusal.status, refusal.message);
            x = Execution::begin(state, start, digest);
        }
        Err(error) => return Err(error),
    }
    x.load(&t.sender)?.sequence += 1;
    Ok(Outcome {
        record: Record {
            round: x.position.round,
            time: now,
            status: status.into(),
            message,
            outputs: x.outputs,
        },
        position: x.position,
        keys: x.keys,
        accounts: x
            .loaded
            .into_iter()
            .filter(|(id, account)| x.stored.get(id) != Some(account))
            .collect(),
    })
}

/// What a transaction changes is visible to its later units, and is stored only
/// when all of them have succeeded.
pub struct Execution<'s> {
    state: &'s dyn State,
    digest: &'s str,
    /// After this transaction.
    position: Position,
    loaded: BTreeMap<String, Account>,
    stored: BTreeMap<String, Account>,
    /// New ones.
    keys: BTreeMap<String, Vec<u8>>,
    outputs: Vec<String>,
    /// That of the sender of the unit that runs now.
    currency: String,
}

impl<'s> Execution<'s> {
    pub fn begin(state: &'s dyn State, start: Position, digest: &'s str) -> Self {
        Self {
            state,
            digest,
            position: Position {
                round: start.round + 1,
                ..start
            },
            loaded: BTreeMap::new(),
            stored: BTreeMap::new(),
            keys: BTreeMap::new(),
            outputs: Vec::new(),
            currency: String::new(),
        }
    }

    fn load(&mut self, id: &str) -> Result<&mut Account> {
        if !self.loaded.contains_key(id) {
            let account = self.state.account(id)?.ok_or_else(|| unknown(id))?;
            self.stored.insert(id.into(), account.clone());
            self.loaded.insert(id.into(), account);
        }
        self.loaded.get_mut(id).ok_or_else(|| unknown(id))
    }

    /// An account of a type, empty for any, and of the sender's currency if both
    /// have one.
    fn find(&mut self, id: &str, kind: &str) -> Result<&mut Account> {
        // A slash is in the name of the row of a currency.
        if id.contains('/') {
            return Err(unknown(id));
        }
        let ours = self.currency.clone();
        let account = self.load(id)?;
        if !kind.is_empty() && account.kind != kind {
            return Err(failed(format!("The account {id} is not a {kind}.")));
        }
        if !ours.is_empty() && !account.currency.is_empty() && account.currency != ours {
            return Err(failed(format!(
                "The account {id} belongs to another currency."
            )));
        }
        Ok(account)
    }

    /// The PEM text of a key, nothing for an empty slot.
    pub fn key(&self, id: &str) -> Result<Vec<u8>> {
        match self.keys.get(id) {
            Some(key) => Ok(key.clone()),
            None if id.is_empty() => Ok(Vec::new()),
            None => self.state.key(id),
        }
    }

    /// Checks the signatures of a transaction and of its units.
    fn verify(&mut self, t: &Transaction<'_>) -> Result<()> {
        let signers: Vec<&String> = std::iter::once(&t.sender).chain(&t.signatories).collect();
        let mut slots = vec![t.slot];
        slots.extend(&t.other_slots);
        if t.other_slots.is_empty() {
            slots.resize(signers.len(), 0);
        }
        let mut signatures = vec![t.signature];
        signatures.extend(&t.others);
        if signatures.len() != signers.len() || slots.len() != signers.len() {
            return Err(wrong(
                "The other signatures and key slots must match other_signatory_ids in number.",
            ));
        }
        let message = t.signed_message();
        for (i, id) in signers.iter().enumerate() {
            if signers[..i].contains(id) {
                return Err(wrong(format!("The account {} signs twice.", named(id))));
            }
            self.check_signature(id, slots[i], &message, signatures[i])?;
        }
        for unit in &t.units {
            self.verify(unit)?;
            // The units are signed on their own as well. Without the consent to
            // this chain, its sender could reuse a unit that was signed for
            // another one.
            for id in std::iter::once(&unit.sender).chain(&unit.signatories) {
                if !signers.contains(&id) {
                    return Err(wrong(format!(
                        "The account {} signs a unit, so it must sign the chain too.",
                        named(id)
                    )));
                }
            }
        }
        Ok(())
    }

    pub fn check_signature(
        &mut self,
        id: &str,
        slot: u64,
        message: &[u8],
        signature: &[u8],
    ) -> Result<()> {
        let account = match self.find(id, "") {
            Err(Fault::Refused(refusal)) => return Err(wrong(refusal.message)),
            found => found?,
        };
        let held = match slot {
            0 | 1 => account.keys[0].clone(),
            2 => account.keys[1].clone(),
            _ => return Err(wrong(format!("Unknown key slot {slot}."))),
        };
        if key::signed(&self.key(&held)?, message, signature) {
            return Ok(());
        }
        Err(wrong(format!(
            "The signature of the account {id} does not match its key."
        )))
    }

    /// The account itself and those that administer it now, also when the query
    /// is for an earlier round: whoever was replaced, perhaps because of a stolen
    /// key, reads no amounts any more. Google does not publish its rule.
    pub fn readers(&mut self, id: &str) -> Result<Vec<String>> {
        let account = self.find(id, "")?.clone();
        let mut readers = vec![id.to_owned()];
        if account.currency.is_empty() {
            return Ok(readers);
        }
        let currency = self.load(&account.currency)?;
        readers.push(currency.operator.clone());
        match account.kind.as_str() {
            USER => readers.extend([account.creator, account.token_manager]),
            TOKEN_MANAGER => readers.push(currency.clearinghouse.clone()),
            _ => {}
        }
        Ok(readers)
    }

    fn all(&mut self, t: &Transaction<'_>) -> Result<()> {
        // Of a chain too, whose units have senders of their own.
        active(self.load(&t.sender)?)?;
        if t.kind.is_some() {
            return self.unit(t);
        }
        for (i, unit) in t.units.iter().enumerate() {
            // An earlier unit may have replaced or removed the key.
            if i > 0 {
                self.currency.clear();
                self.verify(unit)?;
            }
            self.unit(unit)?;
        }
        Ok(())
    }

    fn unit(&mut self, unit: &Transaction<'_>) -> Result<()> {
        self.currency.clear();
        let Some(kind) = unit.kind else {
            return Err("a unit without a kind".into());
        };
        let sender = self.find(&unit.sender, "")?;
        active(sender)?;
        if !kind.sender.is_empty() && sender.kind != kind.sender {
            return Err(denied(format!("The sender must be a {}.", kind.sender)));
        }
        self.currency = sender.currency.clone();
        self.act(kind.action, unit)
    }

    fn act(&mut self, action: Action, unit: &Transaction<'_>) -> Result<()> {
        let (sender, b) = (&unit.sender, &unit.body);
        // The slot of the key that signed the unit.
        let signed = unit.slot.max(1);
        match action {
            Action::TransferPlatformOperator => {
                self.load(sender)?.inactive = true;
                self.create(PLATFORM_OPERATOR, b, |new| new.previous = sender.clone())?;
            }
            Action::CreateCurrencyOperator => {
                let id = self.create(CURRENCY_OPERATOR, b, |new| new.creator = sender.clone())?;
                let row = format!("currency/{id}");
                self.load(&id)?.currency = row.clone();
                let currency = Account {
                    kind: CURRENCY.into(),
                    code: b.currency.clone(),
                    operator: id,
                    ..Default::default()
                };
                self.loaded.insert(row, currency);
            }
            Action::TransferCurrencyOperator => {
                let old = self.find(&b.account, CURRENCY_OPERATOR)?;
                if old.inactive {
                    return Err(failed("The currency operator is not active."));
                }
                old.inactive = true;
                let currency = old.currency.clone();
                let id = self.create(CURRENCY_OPERATOR, b, |new| {
                    new.creator = sender.clone();
                    new.previous = b.account.clone();
                    new.currency = currency.clone();
                })?;
                self.load(&currency)?.operator = id;
            }
            Action::CreateClearinghouse => {
                let ours = self.currency.clone();
                if !self.load(&ours)?.clearinghouse.is_empty() {
                    return Err(exists("The currency has a clearinghouse already."));
                }
                let id = self.create(CLEARINGHOUSE, b, |new| {
                    new.creator = sender.clone();
                    new.currency = ours.clone();
                    new.mode = b.mode;
                })?;
                self.load(&ours)?.clearinghouse = id;
            }
            Action::CreateTokenManager => {
                let ours = self.currency.clone();
                let currency = self.load(&ours)?;
                currency.token_managers += 1;
                if currency.token_managers > MAX_TOKEN_MANAGERS {
                    return Err(exhausted(format!(
                        "The local ledger allows {MAX_TOKEN_MANAGERS} token managers for each currency operator."
                    )));
                }
                self.create(TOKEN_MANAGER, b, |new| {
                    new.creator = sender.clone();
                    new.currency = ours;
                })?;
            }
            Action::CreateAccountManager => {
                if !b.token_manager.is_empty() {
                    self.find(&b.token_manager, TOKEN_MANAGER)?;
                }
                let ours = self.currency.clone();
                self.create(ACCOUNT_MANAGER, b, |new| {
                    new.creator = sender.clone();
                    new.currency = ours;
                    new.token_manager = b.token_manager.clone();
                })?;
            }
            Action::CreateAccount => {
                let mut manager = b.token_manager.clone();
                if manager.is_empty() {
                    manager = self.load(sender)?.token_manager.clone();
                }
                if manager.is_empty() {
                    return Err(failed(
                        "The account manager has no default token manager, so the transaction must name one.",
                    ));
                }
                self.find(&manager, TOKEN_MANAGER)?;
                self.load(sender)?.accounts += 1;
                let ours = self.currency.clone();
                self.create(USER, b, |new| {
                    new.creator = sender.clone();
                    new.currency = ours;
                    new.token_manager = manager;
                    new.roles = b.roles.clone();
                    new.inactive = b.status == 2;
                })?;
            }
            Action::Deactivate => self.managed(sender, b)?.inactive = true,
            Action::Activate => self.managed(sender, b)?.inactive = false,
            Action::AddRoles => {
                let roles = &mut self.managed(sender, b)?.roles;
                roles.extend(&b.roles);
                roles.sort_unstable();
                roles.dedup();
            }
            Action::RemoveRoles => {
                let roles = &mut self.managed(sender, b)?.roles;
                roles.retain(|held| !b.roles.contains(held));
            }
            Action::ChangeManager => {
                self.managed(sender, b)?;
                self.find(&b.manager, ACCOUNT_MANAGER)?;
                consent(unit, &b.manager)?;
                self.load(&b.account)?.creator = b.manager.clone();
            }
            Action::IncreaseLimit => {
                add(&mut self.find(&b.account, TOKEN_MANAGER)?.limit, b.amount)?;
            }
            Action::DecreaseLimit => {
                let manager = self.find(&b.account, TOKEN_MANAGER)?;
                if b.amount > manager.limit - manager.issued {
                    return Err(failed(
                        "The limit would fall below the tokens that are issued.",
                    ));
                }
                manager.limit -= b.amount;
            }
            Action::Mint => {
                if self.receiver(&b.beneficiary)?.token_manager != *sender {
                    return Err(failed("The beneficiary has another token manager."));
                }
                let issuer = self.load(sender)?;
                if b.amount > issuer.limit - issuer.issued {
                    return Err(failed("The issued tokens would exceed the issuance limit."));
                }
                issuer.issued += b.amount;
                add(&mut self.load(&b.beneficiary)?.balance, b.amount)?;
            }
            Action::Burn => {
                let manager = self.find(&b.payer, USER)?.token_manager.clone();
                consent(unit, &b.payer)?;
                if manager != *sender {
                    return Err(failed("The payer has another token manager."));
                }
                let issuer = self.load(sender)?;
                if b.amount > issuer.issued {
                    return Err(failed(
                        "The sender has issued fewer tokens. Tokens of other token managers must be settled first.",
                    ));
                }
                issuer.issued -= b.amount;
                self.load(&b.payer)?.pay(b.amount)?;
            }
            Action::Transfer => return self.transfer(sender, b),
            Action::Settle => return self.settle(sender, b),
            // Never the last key: the one that has just verified the unit is in
            // the other slot.
            Action::RemoveKey => {
                let held = &mut self.load(sender)?.keys[usize::from(b.slot == 2)];
                if b.slot == signed || held.is_empty() {
                    return Err(failed(
                        "The slot is empty or holds the key that signed the transaction.",
                    ));
                }
                held.clear();
            }
            Action::ReplaceKey => {
                if b.slot == signed {
                    return Err(failed(
                        "The slot holds the key that signed the transaction. Sign with the key of the other slot.",
                    ));
                }
                let id = self.keep(b);
                self.load(sender)?.keys[usize::from(b.slot == 2)] = id;
            }
        }
        Ok(())
    }

    fn keep(&mut self, b: &Body) -> String {
        let id = key_id(&b.key);
        self.keys.insert(id.clone(), b.key.clone());
        id
    }

    /// Adds an account with an ID that only this transaction can give.
    fn create(&mut self, kind: &str, b: &Body, fill: impl FnOnce(&mut Account)) -> Result<String> {
        self.position.accounts += 1;
        if self.position.accounts > MAX_ACCOUNTS {
            return Err(exhausted(format!(
                "The local ledger holds at most {MAX_ACCOUNTS} accounts."
            )));
        }
        let seed = format!("{}/{}", self.digest, self.outputs.len());
        let id = hex(&Sha256::digest(seed)[..20]);
        let mut account = Account {
            kind: kind.into(),
            keys: [self.keep(b), String::new()],
            comment: b.comment.clone(),
            ..Default::default()
        };
        fill(&mut account);
        self.loaded.insert(id.clone(), account);
        self.outputs.push(id.clone());
        Ok(id)
    }

    /// The user account of the transaction, which the sender must manage.
    fn managed(&mut self, sender: &str, b: &Body) -> Result<&mut Account> {
        let account = self.find(&b.account, USER)?;
        if account.creator != sender {
            return Err(denied(
                "The sender is not the account manager of this account.",
            ));
        }
        Ok(account)
    }

    fn receiver(&mut self, id: &str) -> Result<&mut Account> {
        let account = self.find(id, USER)?;
        if !account.roles.contains(&RECEIVER) {
            return Err(failed("The beneficiary does not have ROLE_RECEIVER."));
        }
        Ok(account)
    }

    fn transfer(&mut self, sender: &str, b: &Body) -> Result<()> {
        let to = self.receiver(&b.beneficiary)?.token_manager.clone();
        let payer = self.load(sender)?;
        payer.pay(b.amount)?;
        let from = payer.token_manager.clone();
        add(&mut self.load(&b.beneficiary)?.balance, b.amount)?;
        if from == to {
            return Ok(());
        }
        // The payer's token manager now owes the amount to that of the beneficiary.
        let ours = self.currency.clone();
        let house = self.load(&ours)?.clearinghouse.clone();
        let house = self.load(&house)?;
        if house.mode == INSTANT {
            return self.move_reserve(&from, &to, b.amount);
        }
        house.owe(&from, &to, b.amount)
    }

    /// Moves issued tokens and the reserve funds behind them, which the issuance
    /// limit stands for, between two token managers.
    fn move_reserve(&mut self, payer: &str, beneficiary: &str, value: i64) -> Result<()> {
        self.load(beneficiary)?;
        let from = self.load(payer)?;
        if from.issued < value {
            return Err(failed("The payer has issued fewer tokens."));
        }
        from.issued -= value;
        from.limit -= value;
        let to = self.load(beneficiary)?;
        add(&mut to.limit, value)?;
        to.issued += value; // never above the limit
        Ok(())
    }

    fn settle(&mut self, sender: &str, b: &Body) -> Result<()> {
        for id in [&b.payer, &b.beneficiary] {
            self.find(id, TOKEN_MANAGER)?;
        }
        if !(1..self.position.round).contains(&b.round) {
            return Err(failed("round_id must be an executed round."));
        }
        let house = self.load(sender)?;
        if !house
            .debts
            .iter()
            .any(|d| d.payer == b.payer && d.receiver == b.beneficiary && d.amount >= b.amount)
        {
            return Err(failed(
                "The payer does not owe the beneficiary this amount.",
            ));
        }
        house.owe(&b.beneficiary, &b.payer, b.amount)?;
        self.move_reserve(&b.payer, &b.beneficiary, b.amount)
    }
}

/// Requires that an account besides the sender has signed the unit.
fn consent(unit: &Transaction<'_>, id: &str) -> Result<()> {
    if unit.signatories.iter().any(|signer| signer == id) {
        return Ok(());
    }
    Err(denied(format!(
        "The account {id} must sign the transaction too."
    )))
}
