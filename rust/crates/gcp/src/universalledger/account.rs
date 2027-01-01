//! The rows of the ledger and how the API shows them.
use crate::front::{Result, fault, precondition};
use base64::{Engine, engine::general_purpose::STANDARD};
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value, json};

// The types of an account, and that of the row of a currency.
pub const PLATFORM_OPERATOR: &str = "platform operator";
pub const CURRENCY_OPERATOR: &str = "currency operator";
pub const CLEARINGHOUSE: &str = "clearinghouse";
pub const ACCOUNT_MANAGER: &str = "account manager";
pub const TOKEN_MANAGER: &str = "token manager";
pub const USER: &str = "user account";
pub const CURRENCY: &str = "currency";

pub const DEFERRED: u64 = 1;
pub const INSTANT: u64 = 2;
pub const PAYER: u64 = 5;
pub const RECEIVER: u64 = 6;

/// One version of an account, or of a currency. A currency outlives its
/// operators, so it has its own row, named after its first operator. The stored
/// form is that of the Go program.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub struct Account {
    pub kind: String,
    #[serde(skip_serializing_if = "none")]
    pub sequence: i64,
    /// The IDs of the primary and the alternate key, or empty.
    pub keys: [String; 2],
    #[serde(skip_serializing_if = "none")]
    pub comment: String,
    #[serde(skip_serializing_if = "none")]
    pub inactive: bool,
    /// The operator that this one replaced.
    #[serde(skip_serializing_if = "none")]
    pub previous: String,
    /// For a user, the present account manager.
    #[serde(skip_serializing_if = "none")]
    pub creator: String,
    /// The row of the currency.
    #[serde(skip_serializing_if = "none")]
    pub currency: String,
    #[serde(skip_serializing_if = "none")]
    pub token_manager: String,
    #[serde(skip_serializing_if = "none")]
    pub roles: Vec<u64>,
    #[serde(skip_serializing_if = "none")]
    pub balance: i64,
    #[serde(skip_serializing_if = "none")]
    pub issued: i64,
    #[serde(skip_serializing_if = "none")]
    pub limit: i64,
    /// That an account manager created.
    #[serde(skip_serializing_if = "none")]
    pub accounts: i64,
    #[serde(skip_serializing_if = "none")]
    pub mode: u64,
    /// That a clearinghouse tracks.
    #[serde(skip_serializing_if = "none")]
    pub debts: Vec<Debt>,

    // Of a currency.
    #[serde(skip_serializing_if = "none")]
    pub code: String,
    #[serde(skip_serializing_if = "none")]
    pub operator: String,
    #[serde(skip_serializing_if = "none")]
    pub clearinghouse: String,
    #[serde(skip_serializing_if = "none")]
    pub token_managers: i64,
}

fn none<T: Default + PartialEq>(value: &T) -> bool {
    *value == T::default()
}

#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub struct Debt {
    pub payer: String,
    pub receiver: String,
    pub amount: i64,
}

pub fn add(to: &mut i64, value: i64) -> Result<()> {
    *to = to.checked_add(value).ok_or_else(|| {
        fault(
            400,
            "OUT_OF_RANGE",
            "The amount would exceed the largest 64-bit number.",
        )
    })?;
    Ok(())
}

impl Account {
    /// Takes tokens from a user account.
    pub fn pay(&mut self, value: i64) -> Result<()> {
        let why = if self.inactive {
            "The payer is not active."
        } else if !self.roles.contains(&PAYER) {
            "The payer does not have ROLE_PAYER."
        } else if self.balance < value {
            "The balance of the payer is not sufficient."
        } else {
            self.balance -= value;
            return Ok(());
        };
        Err(precondition(why))
    }

    /// Adds to what one token manager owes another. Two token managers have one
    /// net debt, in one direction.
    pub fn owe(&mut self, payer: &str, receiver: &str, value: i64) -> Result<()> {
        let same = |d: &Debt| d.payer == payer && d.receiver == receiver;
        let reverse = |d: &Debt| d.payer == receiver && d.receiver == payer;
        let new = |amount| Debt {
            payer: payer.into(),
            receiver: receiver.into(),
            amount,
        };
        let Some(i) = self.debts.iter().position(|d| same(d) || reverse(d)) else {
            self.debts.push(new(value));
            return Ok(());
        };
        if same(&self.debts[i]) {
            return add(&mut self.debts[i].amount, value);
        }
        match self.debts[i].amount - value {
            0 => drop(self.debts.remove(i)),
            rest if rest < 0 => self.debts[i] = new(-rest),
            rest => self.debts[i].amount = rest,
        }
        Ok(())
    }

    /// The Account message. Without full it leaves the amounts out and names
    /// their paths.
    pub fn view(&self, currency: &Account, round: i64, full: bool) -> (Map<String, Value>, Value) {
        let status = if self.inactive {
            "ACCOUNT_STATUS_INACTIVE"
        } else {
            "ACCOUNT_STATUS_ACTIVE"
        };
        let tokens = |n: i64| json!({"value": n.to_string()});
        let (name, mut details, amounts) = match self.kind.as_str() {
            USER => {
                let roles: Vec<&str> = self.roles.iter().map(|role| role_name(*role)).collect();
                (
                    "userDetails",
                    json!({"accountManagerId": self.creator, "tokenManagerId": self.token_manager,
                        "roles": roles, "accountStatus": status}),
                    vec![("balance", tokens(self.balance))],
                )
            }
            ACCOUNT_MANAGER => (
                "accountManagerDetails",
                json!({"numAccounts": self.accounts, "tokenManagerId": self.token_manager,
                    "currencyOperatorId": currency.operator}),
                vec![],
            ),
            TOKEN_MANAGER => (
                "tokenManagerDetails",
                json!({"currencyOperatorId": currency.operator,
                    "clearinghouseId": currency.clearinghouse}),
                vec![
                    ("issuanceLimit", tokens(self.limit)),
                    ("issuedTokens", tokens(self.issued)),
                ],
            ),
            CLEARINGHOUSE => {
                let mode = match self.mode {
                    DEFERRED => "SETTLEMENT_MODE_DEFERRED",
                    _ => "SETTLEMENT_MODE_INSTANT",
                };
                let debt = |d: &Debt| {
                    json!({"balance": tokens(d.amount), "balancePayerId": d.payer,
                        "balanceReceiverId": d.receiver})
                };
                (
                    "clearinghouseDetails",
                    json!({"accountStatus": status, "currencyOperatorId": currency.operator,
                        "settlementMode": mode}),
                    vec![("balances", self.debts.iter().map(debt).collect())],
                )
            }
            CURRENCY_OPERATOR => (
                "currencyOperatorDetails",
                json!({"accountStatus": status, "currencyCode": currency.code,
                    "platformOperatorId": self.creator, "previousCurrencyOperatorId": self.previous,
                    "clearinghouseId": currency.clearinghouse}),
                vec![],
            ),
            _ => (
                "platformOperatorDetails",
                json!({"accountStatus": status, "previousPlatformOperatorId": self.previous}),
                vec![],
            ),
        };
        let mut hidden = Vec::new();
        for (field, value) in amounts {
            if full {
                details[field] = value;
            } else {
                hidden.push(json!({"redactedPath": format!("account.{name}.{field}"),
                    "reasonCode": "PERMISSION_DENIED",
                    "reason": "Only the account and its managers may read this field, with a signed query."}));
            }
        }
        let out = [
            ("sequenceNumber", self.sequence.to_string().into()),
            ("roundId", round.to_string().into()),
            ("comment", self.comment.as_str().into()),
            (name, details),
        ];
        let out = out.map(|(member, value)| (member.to_owned(), value));
        (out.into_iter().collect(), hidden.into())
    }
}

fn role_name(role: u64) -> &'static str {
    match role {
        PAYER => "ROLE_PAYER",
        RECEIVER => "ROLE_RECEIVER",
        7 => "ROLE_CONTRACT_CREATOR",
        _ => "ROLE_CONTRACT_PARTICIPANT",
    }
}

/// A finalized transaction.
#[derive(Debug, Serialize, Deserialize)]
pub struct Record {
    pub round: i64,
    pub time: String,
    pub status: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub message: String,
    /// The IDs of the created accounts.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub outputs: Vec<String>,
}

impl Record {
    /// The TransactionState message. The ledger runs a digest once, so it has
    /// one attempt, and only what really happened to it.
    pub fn view(&self, digest: &str) -> Value {
        let round = self.round.to_string();
        let mut status = json!({"code": grpc(&self.status)});
        if !self.message.is_empty() {
            status["message"] = STANDARD.encode(&self.message).into();
        }
        let output = |id: &String| {
            json!({"type": "transaction_output",
                "attributes": [{"key": "account_id", "value": id}]})
        };
        let events: Vec<Value> = self.outputs.iter().map(output).collect();
        let event = |kind: &str| json!({"eventTime": self.time, "eventType": kind});
        let mut completed = event("EVENT_TYPE_EXECUTION_COMPLETED");
        completed["eventDetails"] = json!({"executionDetails": {"roundId": round}});
        json!({"transactionAttempts": [{
            "status": "FINALIZED",
            "proofOfInclusion": {"transactionCertificate": {
                "transactionDigestHex": digest, "roundId": round,
                "transactionEffects": {"status": status}, "events": events,
            }},
            "statusEvents": [event("EVENT_TYPE_RECEIVED"), completed, event("EVENT_TYPE_FINALIZED")],
        }]})
    }
}

/// The number of a status in google.rpc.Code.
fn grpc(status: &str) -> i32 {
    match status {
        "OK" => 0,
        "INVALID_ARGUMENT" => 3,
        "NOT_FOUND" => 5,
        "ALREADY_EXISTS" => 6,
        "PERMISSION_DENIED" => 7,
        "RESOURCE_EXHAUSTED" => 8,
        "FAILED_PRECONDITION" => 9,
        "OUT_OF_RANGE" => 11,
        "UNIMPLEMENTED" => 12,
        _ => 13,
    }
}
