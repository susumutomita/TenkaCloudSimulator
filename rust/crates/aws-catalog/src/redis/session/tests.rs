use super::*;
use crate::store::testing::db;
use rusqlite::Connection;

struct Server(Connection);
impl Backend for Server {
    fn login(&mut self, user: &[u8], pass: &[u8]) -> Result<String, String> {
        if user == b"default" && pass == b"test" {
            Ok("default".into())
        } else {
            Err("WRONGPASS denied".into())
        }
    }
    fn expired(&self) -> bool {
        false
    }
    fn holds(&self, _: usize) -> bool {
        true
    }
    fn transaction(
        &self,
        db: i64,
        watches: &Watches,
        run: impl FnOnce(&mut Tx<'_>, &Access) -> Reply,
    ) -> Result<Reply, Refusal> {
        let sql = self.0.unchecked_transaction().unwrap();
        let mut t = Tx::new(&sql, 1, db, 1234, &|| false, watches);
        let reply = run(&mut t, &Access::full());
        t.tell().map_err(|e| Refusal {
            end: false,
            message: e.reply().into(),
        })?;
        sql.commit().unwrap();
        Ok(reply)
    }
}
fn session(watches: Arc<Watches>) -> Session {
    Session::new(
        Node {
            id: 1,
            engine: "valkey".into(),
            version: "7.1.0".into(),
            port: 6380,
            secure: false,
            cluster: false,
        },
        1,
        watches,
    )
}
fn ask(s: &mut Session, h: &mut Server, line: &str) -> Vec<u8> {
    let reply = s.answer(
        h,
        line.split_ascii_whitespace()
            .map(|s| s.as_bytes().to_vec())
            .collect(),
    );
    resp::encode(&reply, s.resp3).unwrap()
}
#[test]
fn an_intervening_write_aborts_exec_even_if_the_value_is_restored() {
    let mut h = Server(db());
    let mut a = session(Arc::default());
    let mut b = session(a.watches.clone());
    for s in [&mut a, &mut b] {
        assert_eq!(ask(s, &mut h, "auth test"), b"+OK\r\n");
    }
    for line in ["set a v", "watch a", "multi"] {
        assert_eq!(ask(&mut a, &mut h, line), b"+OK\r\n");
    }
    assert_eq!(ask(&mut a, &mut h, "set b v"), b"+QUEUED\r\n");
    for line in ["set a other", "set a v"] {
        assert_eq!(ask(&mut b, &mut h, line), b"+OK\r\n");
    }
    assert_eq!(ask(&mut a, &mut h, "exec"), b"*-1\r\n");
    assert_eq!(ask(&mut a, &mut h, "get b"), b"$-1\r\n");
    assert_eq!(a.kept, 0);
}
#[test]
fn hello_auth_and_name_are_applied_before_protocol_switch() {
    let mut h = Server(db());
    let mut s = session(Arc::default());
    assert_eq!(
        ask(&mut s, &mut h, "hello 3 auth default wrong"),
        b"-WRONGPASS denied\r\n"
    );
    assert!(!s.resp3);
    assert!(ask(&mut s, &mut h, "hello 3 auth default test setname first").starts_with(b"%7\r\n"));
    assert_eq!(ask(&mut s, &mut h, "client getname"), b"$5\r\nfirst\r\n");
    assert_eq!(ask(&mut s, &mut h, "get x"), b"_\r\n");
}

#[test]
fn errors_preserve_binary_arguments_and_cannot_split_the_frame() {
    let mut h = Server(db());
    let mut s = session(Arc::default());
    let response = s.answer(&mut h, vec![b"\xff\r\n".to_vec()]);
    assert_eq!(
        resp::encode(&response, false).unwrap(),
        b"-ERR unknown command '\xff  ': the simulator does not serve it\r\n"
    );
}
#[test]
fn exec_keeps_wrong_type_local_and_commits_following_writes() {
    let mut h = Server(db());
    let mut s = session(Arc::default());
    for line in ["auth test", "multi"] {
        assert_eq!(ask(&mut s, &mut h, line), b"+OK\r\n");
    }
    for line in [
        "lpush list a",
        "get list",
        "rpush list b",
        "lrange list 0 -1",
    ] {
        assert_eq!(ask(&mut s, &mut h, line), b"+QUEUED\r\n");
    }
    assert_eq!(ask(&mut s,&mut h,"exec"),b"*4\r\n:1\r\n-WRONGTYPE Operation against a key holding the wrong kind of value\r\n:2\r\n*2\r\n$1\r\na\r\n$1\r\nb\r\n");
    assert_eq!(ask(&mut s, &mut h, "llen list"), b":2\r\n");
}
