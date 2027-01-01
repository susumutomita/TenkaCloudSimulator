//! The Google Cloud Universal Ledger API v1 over a ledger of its own in the
//! database. It verifies the signatures of transactions, runs them one by one
//! and keeps the resulting accounts. It has no validators and no consensus, and
//! it reaches no real network.
//! https://docs.cloud.google.com/universal-ledger/reference/rest
use crate::front::{Result, fault, first, missing, plain, wrong};
use crate::rest::go_json;
use crate::{OWNER, PROJECT, moment};
use base64::Engine;
use base64::engine::{GeneralPurpose, GeneralPurposeConfig, general_purpose::STANDARD};
use http::{Request, Response};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use tenka_sim_core::{Host, schema::Result as Started};

mod account;
mod key;
mod request;
mod run;
mod wire;

use account::{Account, PLATFORM_OPERATOR, Record};
use request::Method;
use run::{Execution, Position, State};
use wire::{About, Query};

/// The name of the local network and of its only endpoint. It is none of the
/// networks that Google runs.
const NETWORK: &str = "local-testing";
const LOCATION: &str = "us-central1";
/// The account of the operator's key. All other IDs are derived from the
/// transaction that creates the account.
const GENESIS: &str = "platform-operator";
/// Documented, in nanoseconds.
const MAX_EXPIRY: i128 = 5 * 60 * 1_000_000_000;

fn hex(bytes: &[u8]) -> String {
    bytes.iter().map(|byte| format!("{byte:02x}")).collect()
}

/// Base64 with its padding, as Go reads it: line ends are skipped, and bits
/// behind the last byte are lost.
fn from_base64(code: &str) -> Option<Vec<u8>> {
    GeneralPurpose::new(
        &base64::alphabet::STANDARD,
        GeneralPurposeConfig::new().with_decode_allow_trailing_bits(true),
    )
    .decode(code.replace(['\r', '\n'], ""))
    .ok()
}

pub fn owns(path: &str) -> bool {
    path.starts_with("/universalledger/")
}

/// Creates the ledger of the project with the public key of the first platform
/// operator. Without a key the database keeps the ledger that it has.
pub fn bind(tx: &Transaction<'_>, operator_key: Option<&[u8]>) -> Started<()> {
    let Some(given) = operator_key else {
        return Ok(());
    };
    let refused = |why: &str| format!("Universal Ledger operator key file: {why}");
    let key = key::alone(given).map_err(|why| refused(&why))?.into_bytes();
    let first: Option<Vec<u8>> = tx
        .query_row(
            "SELECT operator_key FROM gcp_ledger_networks WHERE project=?",
            [PROJECT.get()],
            |r| r.get(0),
        )
        .optional()?;
    if let Some(first) = first {
        if first != key {
            return Err(refused("the ledger of this database began with another key; replace a key with a transaction").into());
        }
        return Ok(());
    }
    let id = run::key_id(&key);
    let operator = Account {
        kind: PLATFORM_OPERATOR.into(),
        keys: [id.clone(), String::new()],
        ..Default::default()
    };
    tx.execute(
        "INSERT INTO gcp_ledger_networks(project,operator_key,round,accounts) VALUES(?,?,1,1)",
        params![PROJECT, key],
    )?;
    tx.execute(
        "INSERT INTO gcp_ledger_keys(project,id,pem) VALUES(?,?,?)",
        params![PROJECT, id, key],
    )?;
    tx.execute(
        "INSERT INTO gcp_ledger_accounts(project,id,round,document) VALUES(?,?,1,?)",
        params![PROJECT, GENESIS, go_json(&operator)?.into_bytes()],
    )?;
    Ok(())
}

/// None without a ledger. Then every method is denied.
fn position(db: &Connection) -> rusqlite::Result<Option<Position>> {
    db.query_row(
        "SELECT round,accounts FROM gcp_ledger_networks WHERE project=?",
        [PROJECT.get()],
        |r| {
            Ok(Position {
                round: r.get(0)?,
                accounts: r.get(1)?,
            })
        },
    )
    .optional()
}

pub fn capabilities(db: &Connection) -> rusqlite::Result<Option<Value>> {
    if position(db)?.is_none() {
        return Ok(None);
    }
    Ok(Some(json!({
        "project": PROJECT, "console": false,
        "endpoint": "/_simulator/providers/gcp/universalledger/v1",
        "methods": [
            "projects.locations.list", "projects.locations.get",
            "projects.locations.endpoints.list", "projects.locations.endpoints.get",
            "projects.locations.endpoints.submitTransaction",
            "projects.locations.endpoints.queryData",
            "projects.locations.endpoints.queryTransactionState",
        ],
        "bounds": [
            "One ledger in the local database, without validators or consensus. A transaction is final when the submit method returns, in a round of its own. Certificates have no validator signatures, checksums or Merkle proofs.",
            "Keys are PEM keys of the P-256 curve with at most 1 KiB. ML-DSA and Tink keys, contracts and operational transactions are refused.",
            "Tokens have no value. Nothing is connected to a network of Google.",
            "At most 1000 accounts, 5000 transactions, 10 token managers for each currency operator, 10 units in a chain and 64 KiB in a request.",
        ],
    })))
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let answer = serve(db, host, subject, request);
    plain(answer, "The local operation could not be completed.")
}

fn serve(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Result<Value> {
    let denied = |message: &str| fault(403, "PERMISSION_DENIED", message);
    if subject != OWNER {
        return Err(denied(
            "Only the owner of the configured project has access.",
        ));
    }
    let method = request::route(request.method().as_str(), request.uri().path())?;
    let tx = db.transaction()?;
    let Some(position) = position(&tx)? else {
        return Err(denied(
            "No local ledger exists. The operator creates one with --universal-ledger-operator-key-file.",
        ));
    };
    method.served()?;
    let options = method.options(request.uri().query().unwrap_or_default())?;
    let message = method.message(request.body())?;
    let parent = format!("projects/{PROJECT}/locations/{LOCATION}");
    let location = json!({"name": parent, "locationId": LOCATION, "displayName": "Iowa"});
    let endpoint = json!({"name": format!("{parent}/endpoints/{NETWORK}")});
    let answer = match method {
        Method::Locations => json!({"locations": [location]}),
        Method::Location => location,
        Method::Endpoints => json!({"endpoints": [endpoint]}),
        Method::Endpoint => endpoint,
        Method::Submit => {
            let digest = submit(&tx, position, &message, moment::shortest(host.unix_nanos()))?;
            json!({"transactionDigestHex": digest})
        }
        Method::Query => query(&tx, position, &message, host.unix_nanos())?,
        _ => transaction_state(&tx, first(&options, "transactionDigestHex"))?,
    };
    tx.commit()?;
    Ok(answer)
}

/// The version of a row that was current in a round.
fn at(tx: &Transaction<'_>, id: &str, round: i64) -> Result<Option<Account>> {
    let document: Option<Vec<u8>> = tx
        .query_row(
            "SELECT document FROM gcp_ledger_accounts WHERE project=? AND id=? AND round<=? ORDER BY round DESC LIMIT 1",
            params![PROJECT, id, round],
            |r| r.get(0),
        )
        .optional()?;
    Ok(document
        .map(|document| serde_json::from_slice(&document))
        .transpose()?)
}

struct Latest<'t>(&'t Transaction<'t>);

impl State for Latest<'_> {
    fn account(&self, id: &str) -> Result<Option<Account>> {
        at(self.0, id, i64::MAX)
    }
    fn key(&self, id: &str) -> Result<Vec<u8>> {
        Ok(self.0.query_row(
            "SELECT pem FROM gcp_ledger_keys WHERE project=? AND id=?",
            [PROJECT.get(), id],
            |r| r.get(0),
        )?)
    }
}

/// Runs a serialized SignedTransaction and returns its digest. A digest that the
/// ledger knows is not run again.
fn submit(tx: &Transaction<'_>, start: Position, raw: &[u8], now: String) -> Result<String> {
    let digest = hex(&Sha256::digest(raw));
    if finalized(tx, &digest)?.is_some() {
        return Ok(digest);
    }
    let transaction = wire::Transaction::read(raw)?;
    let outcome = run::run(&Latest(tx), start, &digest, &transaction, now)?;
    let round = outcome.position.round;
    for (id, key) in outcome.keys {
        tx.execute(
            "INSERT INTO gcp_ledger_keys(project,id,pem) VALUES(?,?,?) ON CONFLICT DO NOTHING",
            params![PROJECT, id, key],
        )?;
    }
    for (id, account) in outcome.accounts {
        tx.execute(
            "INSERT INTO gcp_ledger_accounts(project,id,round,document) VALUES(?,?,?,?)",
            params![PROJECT, id, round, go_json(&account)?.into_bytes()],
        )?;
    }
    tx.execute(
        "UPDATE gcp_ledger_networks SET round=?,accounts=? WHERE project=?",
        params![round, outcome.position.accounts, PROJECT],
    )?;
    tx.execute(
        "INSERT INTO gcp_ledger_transactions(project,digest,document) VALUES(?,?,?)",
        params![PROJECT, digest, go_json(&outcome.record)?.into_bytes()],
    )?;
    Ok(digest)
}

fn finalized(tx: &Transaction<'_>, digest: &str) -> Result<Option<Record>> {
    let document: Option<Vec<u8>> = tx
        .query_row(
            "SELECT document FROM gcp_ledger_transactions WHERE project=? AND digest=?",
            [PROJECT.get(), digest],
            |r| r.get(0),
        )
        .optional()?;
    Ok(document
        .map(|document| serde_json::from_slice(&document))
        .transpose()?)
}

fn transaction_state(tx: &Transaction<'_>, digest: &str) -> Result<Value> {
    let digest = digest.to_lowercase();
    if digest.len() != 64
        || !digest
            .bytes()
            .all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))
    {
        return Err(wrong("A transaction digest has 64 hexadecimal digits."));
    }
    let record = finalized(tx, &digest)?
        .ok_or_else(|| missing("The ledger has no transaction with this digest."))?;
    Ok(record.view(&digest))
}

/// Answers a serialized SignedQueryRequest.
fn query(tx: &Transaction<'_>, latest: Position, raw: &[u8], now: i128) -> Result<Value> {
    let query = Query::read(raw)?;
    let state = Latest(tx);
    let mut x = Execution::begin(&state, latest, "");
    // Without a signature the query is anonymous.
    let signed = !query.signature.is_empty() && !query.sender.is_empty();
    if signed {
        let expiry = query
            .expires
            .map(|(seconds, nanos)| i128::from(seconds) * 1_000_000_000 + i128::from(nanos));
        if !expiry.is_some_and(|expiry| (now..=now + MAX_EXPIRY).contains(&expiry)) {
            return Err(wrong(
                "A signed query needs an expire_time in the next 5 minutes.",
            ));
        }
        x.check_signature(&query.sender, query.slot, query.client, query.signature)?;
    }
    let (id, round) = match query.about {
        About::Account(id, round) => (id, round),
        About::Transaction(digest) => {
            return Ok(json!({"transactionState": transaction_state(tx, &digest)?}));
        }
    };
    let latest = latest.round;
    let round = if round == 0 { latest } else { round };
    if !(1..=latest).contains(&round) {
        let message = format!("The latest round is {latest}.");
        return Err(fault(400, "OUT_OF_RANGE", message));
    }
    let readers = x.readers(&id)?;
    let account =
        at(tx, &id, round)?.ok_or_else(|| missing("The account does not exist in this round."))?;
    let currency = match account.currency.as_str() {
        "" => None,
        id => at(tx, id, round)?,
    };
    let (mut view, hidden) = account.view(
        &currency.unwrap_or_default(),
        round,
        signed && readers.contains(&query.sender),
    );
    let key = x.key(&account.keys[0])?;
    if !key.is_empty() {
        view.insert("publicKey".into(), STANDARD.encode(key).into());
    }
    let mut answer = json!({"account": view});
    if hidden.as_array().is_some_and(|hidden| !hidden.is_empty()) {
        answer["redactedFields"] = hidden;
    }
    Ok(answer)
}
