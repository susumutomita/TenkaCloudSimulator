//! The ledger with the signatures of its accounts. The start with a key is in
//! the tests of the simulator.
use base64::{Engine, engine::general_purpose::STANDARD};
use http::Request;
use openssl::{ec::EcGroup, ec::EcKey, ecdsa::EcdsaSig, nid::Nid, pkey::Private};
use rusqlite::Connection;
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use std::cell::{Cell, RefCell};
use tenka_sim_core::{Host, Task};
use tenka_sim_gcp::{OWNER, universalledger};

const NOW: i64 = 1_793_966_400;
const PAYER: u64 = 5;
const RECEIVER: u64 = 6;

struct Clock;
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        NOW * 1000
    }
    fn elapsed(&self) -> std::time::Duration {
        std::time::Duration::ZERO
    }
    fn random(&self, _: &mut [u8]) -> Result<(), String> {
        Err("the ledger takes nothing by chance".into())
    }
    fn sleep(&self, _: std::time::Duration) -> Task {
        Box::pin(async {})
    }
    fn spawn(&self, _: Task) {}
    fn log(&self, _: &str) {}
}

/// The value of a protobuf field.
enum F {
    N(u64),
    B(Vec<u8>),
}
impl From<u64> for F {
    fn from(n: u64) -> Self {
        Self::N(n)
    }
}
impl From<&str> for F {
    fn from(text: &str) -> Self {
        Self::B(text.into())
    }
}
impl From<Vec<u8>> for F {
    fn from(bytes: Vec<u8>) -> Self {
        Self::B(bytes)
    }
}

fn varint(out: &mut Vec<u8>, mut n: u64) {
    while n > 127 {
        out.push((n as u8) | 128);
        n >>= 7;
    }
    out.push(n as u8);
}

fn encode(fields: &[(u64, F)]) -> Vec<u8> {
    let mut out = Vec::new();
    for (number, field) in fields {
        match field {
            F::N(n) => {
                varint(&mut out, number << 3);
                varint(&mut out, *n);
            }
            F::B(bytes) => {
                varint(&mut out, number << 3 | 2);
                varint(&mut out, bytes.len() as u64);
                out.extend(bytes);
            }
        }
    }
    out
}

macro_rules! message {
    ($($number:expr => $value:expr),* $(,)?) => { encode(&[$(($number, F::from($value))),*]) };
}

fn tokens(n: u64) -> Vec<u8> {
    message!(1 => n)
}

struct Party {
    id: String,
    key: EcKey<Private>,
    sequence: Cell<u64>,
}

impl Party {
    fn new(id: &str) -> Self {
        let curve = EcGroup::from_curve_name(Nid::X9_62_PRIME256V1).unwrap();
        Self {
            id: id.into(),
            key: EcKey::generate(&curve).unwrap(),
            sequence: Cell::new(0),
        }
    }
    fn pem(&self) -> Vec<u8> {
        self.key.public_key_to_pem().unwrap()
    }
    fn sign(&self, data: &[u8]) -> Vec<u8> {
        let signature = EcdsaSig::sign(&Sha256::digest(data), &self.key).unwrap();
        signature.to_der().unwrap()
    }
    fn client(&self, kind: u64, body: &[u8], also: &[&Party], in_chain: bool) -> Vec<u8> {
        let mut out = message!(kind => body.to_vec(), 11 => self.id.as_str(), 9 => "local-testing");
        out.extend(match in_chain {
            true => message!(7 => 1),
            false => message!(3 => self.sequence.get()),
        });
        for party in also {
            out.extend(message!(12 => party.id.as_str()));
        }
        out
    }
    fn signed(&self, client: Vec<u8>, over: &[u8], also: &[&Party]) -> Vec<u8> {
        let mut out = message!(1 => client, 3 => self.sign(over));
        for party in also {
            out.extend(message!(4 => party.sign(over)));
        }
        out
    }
    fn unit(&self, kind: u64, body: &[u8]) -> Vec<u8> {
        let client = self.client(kind, body, &[], true);
        self.signed(client.clone(), &client, &[])
    }
    fn chain(&self, units: &[Vec<u8>], also: &[&Party]) -> Vec<u8> {
        let body: Vec<u8> = units
            .iter()
            .flat_map(|unit| message!(1 => unit.clone()))
            .collect();
        let client = self.client(8, &body, also, false);
        let parts = std::iter::once(&client).chain(units);
        let over: Vec<u8> = parts.flat_map(Sha256::digest).collect();
        self.signed(client, &over, also)
    }
}

struct Ledger(RefCell<Connection>);

impl Ledger {
    fn new(operator: &Party) -> Self {
        let mut db = Connection::open_in_memory().unwrap();
        for sql in include_str!("../../../generated/schema/default.sql").split(';') {
            if sql.trim_start().starts_with("CREATE TABLE gcp_ledger_") {
                db.execute_batch(sql).unwrap();
            }
        }
        let tx = db.transaction().unwrap();
        universalledger::bind(&tx, Some(&operator.pem())).unwrap();
        tx.commit().unwrap();
        Self(RefCell::new(db))
    }
    fn call(&self, method: &str, action: &str, body: Value) -> (u16, Value) {
        let uri = format!(
            "/universalledger/v1/projects/tenkacloud-local/locations/us-central1/endpoints/local-testing{action}"
        );
        let body = match body {
            Value::Null => vec![],
            body => body.to_string().into_bytes(),
        };
        let request = Request::builder().method(method).uri(uri).body(body);
        let reply =
            universalledger::handle(&mut self.0.borrow_mut(), &Clock, &OWNER, &request.unwrap());
        let value = serde_json::from_slice(reply.body()).unwrap();
        (reply.status().as_u16(), value)
    }
    fn submit(&self, raw: &[u8]) -> (u16, Value) {
        let body = json!({"serializedSignedTransaction": STANDARD.encode(raw)});
        self.call("POST", ":submitTransaction", body)
    }
    /// The code, the message and the last created account of a transaction that
    /// the ledger accepts.
    fn finish(&self, by: &Party, raw: &[u8]) -> (u64, String, String) {
        let (status, out) = self.submit(raw);
        assert_eq!(status, 200, "{out}");
        by.sequence.set(by.sequence.get() + 1);
        let digest = out["transactionDigestHex"].as_str().unwrap();
        let action = format!(":queryTransactionState?transactionDigestHex={digest}");
        let (status, out) = self.call("GET", &action, Value::Null);
        assert_eq!(status, 200, "{out}");
        let certificate =
            &out["transactionAttempts"][0]["proofOfInclusion"]["transactionCertificate"];
        let status = &certificate["transactionEffects"]["status"];
        let message = STANDARD.decode(status["message"].as_str().unwrap_or_default());
        let created = certificate["events"].as_array().unwrap().last();
        (
            status["code"].as_u64().unwrap(),
            String::from_utf8(message.unwrap()).unwrap(),
            created.map_or(String::new(), |event| {
                event["attributes"][0]["value"].as_str().unwrap().into()
            }),
        )
    }
    fn run(&self, by: &Party, kind: u64, body: Vec<u8>, also: &[&Party]) -> (u64, String, String) {
        let client = by.client(kind, &body, also, false);
        self.finish(by, &by.signed(client.clone(), &client, also))
    }
    fn must(&self, by: &Party, kind: u64, body: Vec<u8>, also: &[&Party]) -> String {
        let (code, message, id) = self.run(by, kind, body, also);
        assert_eq!(code, 0, "{kind}: {message}");
        id
    }
    fn fails(&self, why: &str, by: &Party, kind: u64, body: Vec<u8>, also: &[&Party]) {
        let (code, message, _) = self.run(by, kind, body, also);
        assert!(code != 0 && message.contains(why), "{kind}: {message}");
    }
    /// A new account. format is the number of the field for the key format.
    fn create(&self, by: &Party, kind: u64, format: u64, more: Vec<u8>) -> Party {
        let mut party = Party::new("");
        let body = [message!(1 => party.pem(), format => 2), more].concat();
        party.id = self.must(by, kind, body, &[]);
        party
    }
    fn query(&self, query: Vec<u8>, by: Option<&Party>) -> (u16, Value) {
        let raw = match by {
            Some(by) => message!(1 => query.clone(), 2 => by.sign(&query)),
            None => message!(1 => query),
        };
        let body = json!({"serializedSignedQueryRequest": STANDARD.encode(raw)});
        self.call("POST", ":queryData", body)
    }
    /// The account in a round as another one, or nobody, sees it.
    fn account(&self, party: &Party, by: Option<&Party>, round: u64) -> Value {
        let mut query = message!(3 => message!(1 => party.id.as_str(), 2 => round));
        if let Some(by) = by {
            let expiry = message!(1 => NOW as u64 + 60);
            query.extend(message!(1 => by.id.as_str(), 2 => expiry));
        }
        let (status, out) = self.query(query, by);
        assert_eq!(status, 200, "{out}");
        out
    }
    fn balance(&self, party: &Party) -> Value {
        let out = self.account(party, Some(party), 0);
        out["account"]["userDetails"]["balance"]["value"].clone()
    }
    fn issued(&self, party: &Party) -> [Value; 2] {
        let out = self.account(party, Some(party), 0);
        ["issuedTokens", "issuanceLimit"]
            .map(|field| out["account"]["tokenManagerDetails"][field]["value"].clone())
    }
}

/// A currency with two token managers and one user of each. Ana has 80 tokens.
struct World {
    ledger: Ledger,
    platform: Party,
    operator: Party,
    house: Party,
    north: Party,
    south: Party,
    manager: Party,
    ana: Party,
    ben: Party,
}

fn world(settlement_mode: u64) -> World {
    let platform = Party::new("platform-operator");
    let ledger = Ledger::new(&platform);
    let operator = ledger.create(&platform, 14, 4, message!(5 => "USD"));
    let house = ledger.create(&operator, 16, 6, message!(5 => settlement_mode));
    let north = ledger.create(&operator, 18, 5, vec![]);
    let south = ledger.create(&operator, 18, 5, vec![]);
    let manager = ledger.create(&operator, 17, 5, message!(3 => north.id.as_str()));
    let roles = || message!(2 => PAYER, 2 => RECEIVER);
    let ana = ledger.create(&manager, 24, 6, roles());
    let of_south = [roles(), message!(7 => south.id.as_str())].concat();
    let ben = ledger.create(&manager, 24, 6, of_south);
    let limit = message!(3 => north.id.as_str(), 2 => tokens(100));
    ledger.must(&house, 19, limit, &[]);
    let mint = message!(1 => tokens(80), 3 => ana.id.as_str());
    ledger.must(&north, 22, mint, &[]);
    World {
        ledger,
        platform,
        operator,
        house,
        north,
        south,
        manager,
        ana,
        ben,
    }
}

fn pay(to: &Party, n: u64) -> Vec<u8> {
    message!(4 => to.id.as_str(), 2 => tokens(n))
}

#[test]
fn tokens_move_within_the_limits_and_debts_are_settled() {
    let w = world(1);
    let (l, north, south) = (&w.ledger, &w.north, &w.south);
    let mint = |n, to: &Party| message!(1 => tokens(n), 3 => to.id.as_str());
    l.fails("issuance limit", north, 22, mint(21, &w.ana), &[]);
    l.fails("another token manager", north, 22, mint(1, &w.ben), &[]);
    l.fails("not sufficient", &w.ana, 30, pay(&w.ben, 81), &[]);
    l.fails("must be a user account", north, 30, pay(&w.ben, 1), &[]);
    l.must(&w.ana, 30, pay(&w.ben, 50), &[]);
    assert_eq!([l.balance(&w.ana), l.balance(&w.ben)], ["30", "50"]);

    // The round before the transfer still shows the old balance.
    let now = l.account(&w.ana, None, 0);
    let round: u64 = now["account"]["roundId"].as_str().unwrap().parse().unwrap();
    let old = l.account(&w.ana, Some(&w.ana), round - 1);
    assert_eq!(old["account"]["userDetails"]["balance"]["value"], "80");
    // Amounts are for the account and its managers.
    assert_eq!(
        now["redactedFields"][0]["redactedPath"],
        "account.userDetails.balance"
    );
    let seen = |by| l.account(&w.ana, Some(by), 0)["redactedFields"].is_null();
    assert_eq!(
        [&w.ben, &w.manager, &w.operator].map(seen),
        [false, true, true]
    );

    let burn = || mint(50, &w.ben);
    l.fails("settled first", south, 23, burn(), &[&w.ben]);
    let settle =
        |n| message!(6 => north.id.as_str(), 7 => south.id.as_str(), 3 => tokens(n), 5 => round);
    l.fails("does not owe", &w.house, 21, settle(51), &[]);
    l.must(&w.house, 21, settle(50), &[]);
    assert_eq!(
        [l.issued(north), l.issued(south)],
        [["30", "50"], ["50", "50"]]
    );
    l.fails("must sign", south, 23, burn(), &[]);
    l.must(south, 23, burn(), &[&w.ben]);

    let user = |party: &Party| message!(2 => party.id.as_str());
    l.must(&w.manager, 25, user(&w.ana), &[]);
    l.fails("not active", &w.ana, 30, pay(&w.ben, 1), &[]);
    l.must(&w.manager, 26, user(&w.ana), &[]);
    let role = message!(3 => w.ben.id.as_str(), 2 => RECEIVER);
    l.must(&w.manager, 28, role, &[]);
    l.fails("ROLE_RECEIVER", &w.ana, 30, pay(&w.ben, 1), &[]);

    let instant = world(2);
    let l = &instant.ledger;
    l.must(&instant.ana, 30, pay(&instant.ben, 50), &[]);
    let issued = [l.issued(&instant.north), l.issued(&instant.south)];
    assert_eq!(issued, [["30", "50"], ["50", "50"]]);
}

#[test]
fn only_what_its_signers_signed_runs_and_only_once() {
    let w = world(1);
    let (l, ana, ben) = (&w.ledger, &w.ana, &w.ben);
    let client = |n| ana.client(30, &pay(ben, n), &[], false);
    let good = client(10);
    let unknown = [client(10), message!(99 => "x")].concat();
    let contract = ana.client(33, &message!(5 => "x"), &[], false);
    for (raw, code) in [
        (ben.signed(good.clone(), &good, &[]), 400),
        (ana.signed(client(11), &good, &[]), 400),
        (ana.signed(unknown.clone(), &unknown, &[]), 400),
        (ana.unit(30, &pay(ben, 1)), 400),
        (ana.signed(contract.clone(), &contract, &[]), 501),
    ] {
        assert_eq!(l.submit(&raw).0, code);
    }
    let raw = ana.signed(good.clone(), &good, &[]);
    assert_eq!(l.finish(ana, &raw).0, 0);
    assert_eq!((l.submit(&raw).0, l.balance(ana)), (200, json!("70")));
    // The same content with another signature has an old sequence number.
    assert_eq!(l.submit(&ana.signed(good.clone(), &good, &[])).0, 400);

    // A chain succeeds or fails as a whole, and all signers of its units sign it.
    let units = |back| [ana.unit(30, &pay(ben, 70)), ben.unit(30, &pay(ana, back))];
    assert_eq!(l.submit(&w.manager.chain(&units(5), &[ana])).0, 400);
    let failed = l.finish(&w.manager, &w.manager.chain(&units(81), &[ana, ben]));
    assert_eq!((failed.0, l.balance(ana)), (9, json!("70")));
    let done = l.finish(&w.manager, &w.manager.chain(&units(80), &[ana, ben]));
    assert_eq!((done.0, l.balance(ana)), (0, json!("80")));
}

#[test]
fn replaced_keys_and_operators_lose_their_power() {
    let w = world(1);
    let (l, ana) = (&w.ledger, &w.ana);
    let second = Party::new(&ana.id);
    let alternate = |raw: Vec<u8>| [raw, message!(5 => 2)].concat();
    let remove = |slot: u64| message!(1 => slot);
    l.must(ana, 37, message!(1 => 2, 2 => second.pem(), 3 => 2), &[]);
    l.fails("holds the key", ana, 36, remove(1), &[]);
    // Each unit removes the key that signs the other one: both keys stay.
    let lost = [
        alternate(second.unit(36, &remove(1))),
        ana.unit(36, &remove(2)),
    ];
    let (code, why, _) = l.finish(ana, &ana.chain(&lost, &[]));
    assert!(code == 3 && why.contains("does not match its key"), "{why}");
    let client = ana.client(36, &remove(1), &[], false);
    let removal = alternate(second.signed(client.clone(), &client, &[]));
    assert_eq!(l.finish(ana, &removal).0, 0);
    let client = ana.client(30, &pay(&w.ben, 1), &[], false);
    assert_eq!(l.submit(&ana.signed(client.clone(), &client, &[])).0, 400);

    // A replaced operator reads no amounts, also not those of its own time.
    let seen = l.account(&w.north, Some(&w.operator), 0);
    assert!(seen["redactedFields"].is_null());
    let round = seen["account"]["roundId"]
        .as_str()
        .unwrap()
        .parse()
        .unwrap();
    let old = message!(6 => w.operator.id.as_str());
    let next = l.create(&w.platform, 15, 5, old);
    for (by, hidden) in [(&w.operator, true), (&next, false)] {
        for round in [0, round] {
            let seen = l.account(&w.north, Some(by), round);
            assert_eq!(seen["redactedFields"].is_array(), hidden);
        }
    }
}
