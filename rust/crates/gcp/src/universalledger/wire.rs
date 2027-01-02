//! The messages that a client signs and sends, checked as far as the ledger is
//! not needed. The field numbers are those of the official definitions:
//! https://github.com/googleapis/googleapis/tree/master/google/cloud/universalledger/v1
use super::account::{
    ACCOUNT_MANAGER, CLEARINGHOUSE, CURRENCY_OPERATOR, DEFERRED, INSTANT, PLATFORM_OPERATOR,
    TOKEN_MANAGER, USER,
};
use super::{NETWORK, key};
use crate::front::{Fault, Result, unserved, wrong};
use crate::protowire::{Element, Malformed, each};
use crate::text::quote;
use sha2::{Digest, Sha256};

/// Documented, in bytes.
const MAX_ID: usize = 60;
/// Documented, in characters.
const MAX_COMMENT: usize = 128;
const MAX_UNITS: usize = 10;
const KEY_FORMAT_PEM_EC_P256_SHA256: u64 = 2;

/// Why a message cannot be read. Ignoring a field that the ledger does not know
/// would execute less than was signed.
enum Broken {
    Malformed,
    Unknown,
    Refused(Fault),
}
type Read<T> = std::result::Result<T, Broken>;

impl From<Malformed> for Broken {
    fn from(_: Malformed) -> Self {
        Self::Malformed
    }
}
impl From<Fault> for Broken {
    fn from(fault: Fault) -> Self {
        Self::Refused(fault)
    }
}
impl Broken {
    fn refusal(self, name: &str, message: &str) -> Fault {
        let why = match self {
            Self::Malformed => "malformed protocol buffer",
            Self::Unknown => "a field that the simulator does not know",
            Self::Refused(fault) => return fault,
        };
        wrong(format!("The {name} is not a serialized {message}: {why}."))
    }
}

fn bytes<'m>(e: &Element<'m>) -> Read<&'m [u8]> {
    (e.wire == 2).then_some(e.data).ok_or(Broken::Malformed)
}
fn text(e: &Element<'_>) -> Read<String> {
    String::from_utf8(bytes(e)?.to_vec()).map_err(|_| Broken::Malformed)
}
fn number(e: &Element<'_>) -> Read<u64> {
    (e.wire == 0).then_some(e.value).ok_or(Broken::Malformed)
}
fn signed(e: &Element<'_>) -> Read<i64> {
    number(e).map(u64::cast_signed)
}
fn numbers(e: &Element<'_>, to: &mut Vec<u64>) -> Read<()> {
    e.numbers(|n| {
        to.push(n);
        Ok(())
    })
}

#[derive(Clone, Copy, PartialEq, Debug)]
enum Field {
    Key,
    KeyFormat,
    Comment,
    Currency,
    Account,
    Manager,
    Payer,
    Beneficiary,
    TokenManager,
    Roles,
    Status,
    Mode,
    Slot,
    Amount,
    Round,
}
use Field as F;

#[derive(Clone, Copy, PartialEq, Debug)]
pub enum Action {
    TransferPlatformOperator,
    CreateCurrencyOperator,
    TransferCurrencyOperator,
    CreateClearinghouse,
    CreateAccountManager,
    CreateTokenManager,
    IncreaseLimit,
    DecreaseLimit,
    Settle,
    Mint,
    Burn,
    CreateAccount,
    Deactivate,
    Activate,
    AddRoles,
    RemoveRoles,
    ChangeManager,
    Transfer,
    RemoveKey,
    ReplaceKey,
}

/// A transaction kind: the type of the account that may send it, empty for any,
/// its fields by number and its effect.
#[derive(Debug)]
pub struct Kind {
    pub sender: &'static str,
    fields: &'static [(u64, Field)],
    pub action: Action,
}

/// The kinds by their field number in ClientTransaction.
#[rustfmt::skip]
static KINDS: [(u64, Kind); 20] = {
    use Action as A;
    const fn kind(sender: &'static str, action: A, fields: &'static [(u64, F)]) -> Kind {
        Kind { sender, fields, action }
    }
    [
        (13, kind(PLATFORM_OPERATOR, A::TransferPlatformOperator, &[(1, F::Key), (3, F::KeyFormat), (2, F::Comment)])),
        (14, kind(PLATFORM_OPERATOR, A::CreateCurrencyOperator, &[(1, F::Key), (4, F::KeyFormat), (2, F::Comment), (5, F::Currency)])),
        (15, kind(PLATFORM_OPERATOR, A::TransferCurrencyOperator, &[(1, F::Key), (5, F::KeyFormat), (2, F::Comment), (6, F::Account)])),
        (16, kind(CURRENCY_OPERATOR, A::CreateClearinghouse, &[(1, F::Key), (6, F::KeyFormat), (4, F::Comment), (5, F::Mode)])),
        (17, kind(CURRENCY_OPERATOR, A::CreateAccountManager, &[(1, F::Key), (5, F::KeyFormat), (3, F::TokenManager), (4, F::Comment)])),
        (18, kind(CURRENCY_OPERATOR, A::CreateTokenManager, &[(1, F::Key), (5, F::KeyFormat), (4, F::Comment)])),
        (19, kind(CLEARINGHOUSE, A::IncreaseLimit, &[(3, F::Account), (2, F::Amount)])),
        (20, kind(CLEARINGHOUSE, A::DecreaseLimit, &[(3, F::Account), (2, F::Amount)])),
        (21, kind(CLEARINGHOUSE, A::Settle, &[(6, F::Payer), (7, F::Beneficiary), (3, F::Amount), (5, F::Round)])),
        (22, kind(TOKEN_MANAGER, A::Mint, &[(1, F::Amount), (3, F::Beneficiary)])),
        (23, kind(TOKEN_MANAGER, A::Burn, &[(1, F::Amount), (3, F::Payer)])),
        (24, kind(ACCOUNT_MANAGER, A::CreateAccount, &[(1, F::Key), (6, F::KeyFormat), (2, F::Roles), (3, F::Status), (4, F::Comment), (7, F::TokenManager)])),
        (25, kind(ACCOUNT_MANAGER, A::Deactivate, &[(2, F::Account)])),
        (26, kind(ACCOUNT_MANAGER, A::Activate, &[(2, F::Account)])),
        (27, kind(ACCOUNT_MANAGER, A::AddRoles, &[(3, F::Account), (2, F::Roles)])),
        (28, kind(ACCOUNT_MANAGER, A::RemoveRoles, &[(3, F::Account), (2, F::Roles)])),
        (29, kind(ACCOUNT_MANAGER, A::ChangeManager, &[(3, F::Account), (4, F::Manager)])),
        (30, kind(USER, A::Transfer, &[(4, F::Beneficiary), (2, F::Amount)])),
        (36, kind("", A::RemoveKey, &[(1, F::Slot)])),
        (37, kind("", A::ReplaceKey, &[(1, F::Slot), (2, F::Key), (3, F::KeyFormat)])),
    ]
};

/// Why the ledger does not run a documented kind.
pub fn refused(number: u64) -> Option<&'static str> {
    match number {
        6 => Some(
            "Operational transactions are not served: the simulator makes no network snapshots.",
        ),
        31..=35 => Some(
            "Contracts are not served: the simulator does not run GCULpy code and has no contract token manager.",
        ),
        _ => None,
    }
}

/// The fields of all kinds. Each kind has some of them.
#[derive(Debug, Default)]
pub struct Body {
    /// PEM text, after the check that of the key alone.
    pub key: Vec<u8>,
    key_format: u64,
    pub comment: String,
    pub currency: String,
    pub account: String,
    pub manager: String,
    pub payer: String,
    pub beneficiary: String,
    /// Optional: the default one is that of the account manager.
    pub token_manager: String,
    /// Sorted, each once.
    pub roles: Vec<u64>,
    pub status: u64,
    pub mode: u64,
    pub slot: u64,
    pub amount: i64,
    pub round: i64,
}

impl Body {
    fn set(&mut self, field: Field, e: &Element<'_>) -> Read<()> {
        match field {
            F::Key => self.key = bytes(e)?.to_vec(),
            F::KeyFormat => self.key_format = number(e)?,
            F::Comment => self.comment = text(e)?,
            F::Currency => self.currency = text(e)?,
            F::Account => self.account = text(e)?,
            F::Manager => self.manager = text(e)?,
            F::Payer => self.payer = text(e)?,
            F::Beneficiary => self.beneficiary = text(e)?,
            F::TokenManager => self.token_manager = text(e)?,
            F::Roles => numbers(e, &mut self.roles)?,
            F::Status => self.status = number(e)?,
            F::Mode => self.mode = number(e)?,
            F::Slot => self.slot = number(e)?,
            // A CurrencyValue message.
            F::Amount => each(bytes(e)?, |e| match e.number {
                1 => signed(&e).map(|n| self.amount = n),
                _ => Err(Broken::Unknown),
            })?,
            F::Round => self.round = signed(e)?,
        }
        Ok(())
    }

    fn check(&mut self, kind: &Kind) -> Result<()> {
        let has = |field| kind.fields.iter().any(|f| f.1 == field);
        if has(F::Key) {
            if self.key_format != KEY_FORMAT_PEM_EC_P256_SHA256 {
                return Err(unserved(
                    "Only keys of the format KEY_FORMAT_PEM_EC_P256_SHA256 are served. Without a key_format, Google Cloud expects the deprecated Tink format.",
                ));
            }
            self.key = key::alone(&self.key)
                .map_err(|why| wrong(format!("The public key is not valid: {why}.")))?
                .into_bytes();
        }
        for (field, id) in [
            (F::Account, &self.account),
            (F::Manager, &self.manager),
            (F::Payer, &self.payer),
            (F::Beneficiary, &self.beneficiary),
        ] {
            if has(field) && (id.is_empty() || id.len() > MAX_ID) {
                return Err(wrong(format!(
                    "Give the ID of every account that the transaction names, with at most {MAX_ID} characters."
                )));
            }
        }
        if let Some(role) = self.roles.iter().find(|role| !(5..=8).contains(*role)) {
            return Err(wrong(format!("Unknown role {role}.")));
        }
        let code = self.currency.as_bytes();
        let why = if self.token_manager.len() > MAX_ID {
            format!("An account ID has at most {MAX_ID} characters.")
        } else if self.comment.chars().count() > MAX_COMMENT {
            format!("A comment has at most {MAX_COMMENT} characters.")
        } else if has(F::Amount) && self.amount <= 0 {
            "The amount must be positive.".into()
        } else if has(F::Currency) && !(code.len() == 3 && code.iter().all(u8::is_ascii_uppercase))
        {
            "currency_code must be a 3-capital-letter ISO 4217 code.".into()
        } else if has(F::Mode) && ![DEFERRED, INSTANT].contains(&self.mode) {
            "settlement_mode must be SETTLEMENT_MODE_DEFERRED or SETTLEMENT_MODE_INSTANT.".into()
        } else if has(F::Slot) && ![1, 2].contains(&self.slot) {
            "key_slot must be KEY_SLOT_PRIMARY or KEY_SLOT_ALTERNATE.".into()
        } else if has(F::Roles) && has(F::Account) && self.roles.is_empty() {
            "Give the roles to change.".into()
        } else if self.status > 2 {
            format!("Unknown account status {}.", self.status)
        } else {
            self.roles.sort_unstable();
            self.roles.dedup();
            return Ok(());
        };
        Err(wrong(why))
    }
}

/// A SignedTransaction with the ClientTransaction inside it.
#[derive(Debug, Default)]
pub struct Transaction<'m> {
    raw: &'m [u8],
    client: &'m [u8],
    pub signature: &'m [u8],
    pub slot: u64,
    pub others: Vec<&'m [u8]>,
    pub other_slots: Vec<u64>,
    pub sender: String,
    pub signatories: Vec<String>,
    pub sequence: i64,
    /// None for a chain, which has units.
    pub kind: Option<&'static Kind>,
    pub body: Body,
    pub units: Vec<Transaction<'m>>,
}

impl<'m> Transaction<'m> {
    pub fn read(raw: &'m [u8]) -> Result<Self> {
        Self::decode(raw, false)
    }

    fn decode(raw: &'m [u8], in_chain: bool) -> Result<Self> {
        let mut t = Transaction {
            raw,
            ..Default::default()
        };
        let mut network = String::new();
        let mut chained = 0;
        let mut units = Vec::new();
        let mut bodies = 0;
        each(raw, |e| {
            match e.number {
                1 => t.client = bytes(&e)?,
                3 => t.signature = bytes(&e)?,
                4 => t.others.push(bytes(&e)?),
                5 => t.slot = number(&e)?,
                6 => numbers(&e, &mut t.other_slots)?,
                _ => return Err(Broken::Unknown),
            }
            Ok(())
        })
        .and_then(|()| {
            each(t.client, |e| {
                match e.number {
                    3 => t.sequence = signed(&e)?,
                    7 => chained = number(&e)?,
                    9 => network = text(&e)?,
                    11 => t.sender = text(&e)?,
                    12 => t.signatories.push(text(&e)?),
                    8 => {
                        bodies += 1;
                        each(bytes(&e)?, |e| match e.number {
                            1 => bytes(&e).map(|unit| units.push(unit)),
                            _ => Err(Broken::Unknown),
                        })?;
                    }
                    other => {
                        let data = bytes(&e)?;
                        bodies += 1;
                        if let Some(why) = refused(other) {
                            return Err(unserved(why).into());
                        }
                        let (_, kind) = KINDS
                            .iter()
                            .find(|(number, _)| *number == other)
                            .ok_or(Broken::Unknown)?;
                        t.kind = Some(kind);
                        each(data, |e| {
                            let field = kind.fields.iter().find(|(number, _)| *number == e.number);
                            t.body.set(field.ok_or(Broken::Unknown)?.1, &e)
                        })?;
                        t.body.check(kind)?;
                    }
                }
                Ok(())
            })
        })
        .map_err(|broken| broken.refusal("transaction", "SignedTransaction"))?;
        let why = if bodies != 1 {
            "A transaction must have exactly one kind.".into()
        } else if network != NETWORK {
            format!(
                "The transaction is for the network {}, not \"{NETWORK}\".",
                named(&network)
            )
        } else if (chained != 0) != in_chain {
            "chained_unit must be true in the units of a chain and false elsewhere.".into()
        } else if in_chain && (t.sequence != 0 || t.kind.is_none()) {
            "A unit of a chain has no sequence number and is not a chain itself.".into()
        } else if t.kind.is_none() && !(1..=MAX_UNITS).contains(&units.len()) {
            format!("A chain must have 1 to {MAX_UNITS} units.")
        } else {
            t.units = units
                .into_iter()
                .map(|unit| Self::decode(unit, true))
                .collect::<Result<_>>()?;
            return Ok(t);
        };
        Err(wrong(why))
    }

    /// What the sender and the other signatories sign: the client transaction,
    /// or for a chain the digests of it and of each signed unit.
    pub fn signed_message(&self) -> Vec<u8> {
        if self.kind.is_some() {
            return self.client.into();
        }
        let parts = std::iter::once(self.client).chain(self.units.iter().map(|unit| unit.raw));
        parts.flat_map(Sha256::digest).collect()
    }
}

/// A text of the caller in a message, bounded and in quotes.
pub fn named(text: &str) -> String {
    quote(&text.chars().take(MAX_ID).collect::<String>())
}

/// A SignedQueryRequest with the ClientQuery inside it.
#[derive(Debug, Default)]
pub struct Query<'m> {
    /// What the sender signs.
    pub client: &'m [u8],
    pub signature: &'m [u8],
    pub slot: u64,
    pub sender: String,
    /// Seconds and nanoseconds.
    pub expires: Option<(i64, i64)>,
    pub about: About,
}

#[derive(Debug)]
pub enum About {
    /// The ID of an account and a round, 0 for the latest.
    Account(String, i64),
    /// The digest of a transaction.
    Transaction(String),
}
impl Default for About {
    fn default() -> Self {
        Self::Transaction(String::new())
    }
}

impl<'m> Query<'m> {
    pub fn read(raw: &'m [u8]) -> Result<Self> {
        let mut q = Query::default();
        let mut account: Option<(String, i64)> = None;
        let mut transaction: Option<String> = None;
        each(raw, |e| {
            match e.number {
                1 => q.client = bytes(&e)?,
                2 => q.signature = bytes(&e)?,
                3 => q.slot = number(&e)?,
                _ => return Err(Broken::Unknown),
            }
            Ok(())
        })
        .and_then(|()| {
            each(q.client, |e| {
                match e.number {
                    1 => q.sender = text(&e)?,
                    2 => {
                        let data = bytes(&e)?;
                        let (seconds, nanos) = q.expires.get_or_insert_default();
                        each(data, |e| match e.number {
                            1 => signed(&e).map(|n| *seconds = n),
                            2 => signed(&e).map(|n| *nanos = n),
                            _ => Err(Broken::Unknown),
                        })?;
                    }
                    3 => {
                        let data = bytes(&e)?;
                        let (id, round) = account.get_or_insert_default();
                        each(data, |e| match e.number {
                            1 => text(&e).map(|t| *id = t),
                            2 => signed(&e).map(|n| *round = n),
                            _ => Err(Broken::Unknown),
                        })?;
                    }
                    4 => {
                        let data = bytes(&e)?;
                        let digest = transaction.get_or_insert_default();
                        each(data, |e| match e.number {
                            1 => text(&e).map(|t| *digest = t),
                            _ => Err(Broken::Unknown),
                        })?;
                    }
                    _ => return Err(Broken::Unknown),
                }
                Ok(())
            })
        })
        .map_err(|broken| broken.refusal("query", "SignedQueryRequest"))?;
        q.about = match (account, transaction) {
            (Some((id, round)), None) => About::Account(id, round),
            (None, Some(digest)) => About::Transaction(digest),
            _ => {
                return Err(wrong(
                    "A query must be for an account or for a transaction.",
                ));
            }
        };
        Ok(q)
    }
}
