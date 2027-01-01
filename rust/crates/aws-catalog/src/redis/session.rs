//! Redis connection state. Only the host adapter can establish identity or
//! acquire the owner's transaction. All responses are bounded before commit.
use super::{
    access::Access,
    command::{self, Command, lower},
    node::{CROSS_SLOT, Node, bulk, one_slot},
    resp::{
        self,
        Reply::{self, *},
    },
    store::{self, Tx, Watcher, Watches},
    strings::{err, ok},
};
use std::sync::Arc;
mod control;
type Args = Vec<Vec<u8>>;
const MAX_QUEUED: usize = 1000;
const KEPT: usize = 4 << 20;
const PER_ITEM: usize = 48;

pub struct Refusal {
    pub end: bool,
    pub message: String,
}
pub trait Backend {
    /// Validate the credential, Connect permission and current cache owner
    /// before installing the new identity. Return the Redis user name.
    fn login(&mut self, user: &[u8], password: &[u8]) -> Result<String, String>;
    fn expired(&self) -> bool;
    fn holds(&self, bytes: usize) -> bool;
    /// Recheck identity and Connect on each command, and reread the owning
    /// generation inside the same SQL transaction as the data operation.
    fn transaction(
        &self,
        db: i64,
        watches: &Watches,
        run: impl FnOnce(&mut Tx<'_>, &Access) -> Reply,
    ) -> Result<Reply, Refusal>;
}

pub struct Session {
    pub node: Node,
    pub id: i64,
    pub resp3: bool,
    pub ended: bool,
    pub kept: usize,
    db: i64,
    user: Option<String>,
    name: Vec<u8>,
    multi: bool,
    queued: Vec<Args>,
    aborted: bool,
    watched: Watcher,
    watches: Arc<Watches>,
}
impl Session {
    pub fn new(node: Node, id: i64, watches: Arc<Watches>) -> Self {
        Self {
            node,
            id,
            resp3: false,
            ended: false,
            kept: 0,
            db: 0,
            user: None,
            name: vec![],
            multi: false,
            queued: vec![],
            aborted: false,
            watched: watches.watcher(),
            watches,
        }
    }
    fn refuse(&mut self, reply: Reply) -> Reply {
        self.aborted = self.multi;
        reply
    }
    fn end_multi(&mut self) {
        self.queued.clear();
        self.multi = false;
        self.aborted = false;
        self.watched.unwatch();
        self.kept = 0;
    }
    /// Called once per non-empty RESP frame. Return encoded bytes without an
    /// additional array envelope, including for EXEC.
    pub fn answer(&mut self, host: &mut impl Backend, args: Args) -> Reply {
        let Some(first) = args.first() else {
            return Raw(vec![]);
        };
        let Some(cmd) = command::get(&lower(first)) else {
            // Go fmt %.128s truncates after 128 runes, counting each invalid byte.
            let length = first
                .utf8_chunks()
                .flat_map(|part| {
                    part.valid()
                        .chars()
                        .map(char::len_utf8)
                        .chain(part.invalid().iter().map(|_| 1))
                })
                .take(128)
                .sum::<usize>();
            return self.refuse(resp::argument_error(
                "ERR unknown command '",
                &first[..length],
                "': the simulator does not serve it",
            ));
        };
        if !cmd.takes(args.len()) {
            return self.refuse(command::arity(&args));
        }
        if self.user.is_none() && !cmd.open {
            return err("NOAUTH Authentication required.");
        }
        if self.user.is_some() && host.expired() {
            self.ended = true;
            return err("ERR An IAM authenticated connection ends after 12 hours.");
        }
        if self.multi && cmd.open && cmd.name != "quit" {
            return self.refuse(err("ERR Command not allowed inside a transaction"));
        }
        if self.multi && !cmd.outside.is_empty() {
            return err(cmd.outside);
        }
        match cmd.name {
            "auth" | "hello" | "quit" => return self.direct(host, cmd.name, &args),
            "discard" => {
                if !self.multi {
                    return err("ERR DISCARD without MULTI");
                }
                let result = self.apply(host, cmd, &args, true);
                if matches!(result, Error(_)) {
                    return self.refuse(result);
                }
                self.end_multi();
                return ok();
            }
            "exec" => {
                if !self.multi {
                    return err("ERR EXEC without MULTI");
                }
                let reply = self.exec(host, cmd, &args);
                self.end_multi();
                return reply;
            }
            _ => {}
        }
        if !self.multi {
            return self.apply(host, cmd, &args, false);
        }
        let kept = self.kept + args.iter().map(|b| b.len() + PER_ITEM).sum::<usize>();
        if self.queued.len() == MAX_QUEUED || kept > KEPT || !host.holds(kept) {
            return self.refuse(err("ERR The simulator queues at most 1000 commands and 4 MB, and 128 MB for all connections together."));
        }
        let reply = self.apply(host, cmd, &args, true);
        if matches!(reply, Error(_) | BinaryError(_)) {
            return self.refuse(reply);
        }
        self.queued.push(args);
        self.kept = kept;
        Status("QUEUED".into())
    }

    fn exec(&mut self, host: &impl Backend, cmd: &Command, args: &[Vec<u8>]) -> Reply {
        if self.node.cluster
            && !one_slot(
                self.queued
                    .iter()
                    .flat_map(|a| command::get(&lower(&a[0])).expect("validated").keys(a)),
            )
        {
            return err(CROSS_SLOT);
        }
        if self.aborted {
            return err("EXECABORT Transaction discarded because of previous errors.");
        }
        self.multi = false;
        self.apply(host, cmd, args, false)
    }
    fn apply(
        &mut self,
        host: &impl Backend,
        cmd: &Command,
        args: &[Vec<u8>],
        check_only: bool,
    ) -> Reply {
        let watches = self.watches.clone();
        let old = self.db;
        let result = host.transaction(old, &watches, |t, access| {
            let blocked = self.refuses(t, access, cmd, args);
            if check_only {
                return blocked.map_or(Null, Error);
            }
            let reply = if cmd.name == "exec" {
                if let Some(reason) = blocked {
                    err(&format!(
                        "EXECABORT Transaction discarded because of: {reason}"
                    ))
                } else if t.changed(&self.watched) {
                    NoneArray
                } else {
                    let queued = std::mem::take(&mut self.queued);
                    let mut result = vec![format!("*{}\r\n", queued.len()).into_bytes()];
                    let mut size = result[0].len();
                    if queued.is_empty() && (t.over() || !host.holds(self.kept + size)) {
                        t.fail(store::Error::Reply);
                    }
                    for a in queued {
                        if t.over() {
                            break;
                        }
                        let c = command::get(&lower(&a[0])).expect("validated");
                        let answer = match self.refuses(t, access, c, &a) {
                            Some(reason) => Error(reason),
                            None => self.run(host, t, c, &a),
                        };
                        let Some(bytes) = self.encode(host, t, &answer, size) else {
                            break;
                        };
                        size += bytes.len();
                        result.push(bytes);
                    }
                    self.db = t.db;
                    return Raw(result);
                }
            } else if let Some(reason) = blocked {
                Error(reason)
            } else {
                self.run(host, t, cmd, args)
            };
            self.db = t.db;
            Raw(self.encode(host, t, &reply, 0).into_iter().collect())
        });
        match result {
            Ok(reply) => reply,
            Err(e) => {
                self.db = old;
                self.ended |= e.end;
                Error(e.message)
            }
        }
    }
    fn encode(
        &self,
        host: &impl Backend,
        t: &mut Tx<'_>,
        reply: &Reply,
        previous: usize,
    ) -> Option<Vec<u8>> {
        match resp::encode_checked(reply, self.resp3, |n| {
            previous + n <= resp::MAX_REPLY && host.holds(self.kept + previous + n) && !t.over()
        }) {
            Ok(bytes) => Some(bytes),
            Err(_) => {
                t.fail(store::Error::Reply);
                None
            }
        }
    }
    fn refuses(
        &self,
        t: &mut Tx<'_>,
        access: &Access,
        cmd: &Command,
        args: &[Vec<u8>],
    ) -> Option<String> {
        access
            .refuses(cmd, args, || t.over())
            .or_else(|| (self.node.cluster && !one_slot(cmd.keys(args))).then(|| CROSS_SLOT.into()))
    }
    fn run(&mut self, host: &impl Backend, t: &mut Tx<'_>, cmd: &Command, a: &[Vec<u8>]) -> Reply {
        let saved = cmd.categories.contains(&"write").then(|| t.begin_write());
        let reply = match cmd.name {
            "multi" => {
                self.multi = true;
                ok()
            }
            "watch" => self.watch(host, t, &a[1..]),
            "unwatch" => {
                self.watched.unwatch();
                self.kept = 0;
                ok()
            }
            "ping" if a.len() == 1 => Status("PONG".into()),
            "ping" if a.len() > 2 => command::arity(a),
            "ping" | "echo" => Bulk(a[1].clone()),
            "select" => self.node.select(&mut t.db, &a[1]),
            "client" => self.client(a),
            "cluster" => self.node.cluster(a),
            "command" => command::list(a),
            "info" => self.node.info(),
            "acl" if a.len() == 2 && a[1].eq_ignore_ascii_case(b"whoami") => {
                bulk(self.user.as_deref().unwrap_or_default())
            }
            "acl" => err("ERR the simulator serves ACL WHOAMI only"),
            "readonly" | "readwrite" => ok(),
            _ if cmd.categories.contains(&"keyspace") => super::keyspace::run(t, cmd.name, a),
            _ if cmd.categories.contains(&"string") => super::strings::run(t, cmd.name, a),
            _ => super::collections::run(t, cmd.name, a),
        };
        if let Some(saved) = saved {
            t.end_write(saved, matches!(reply, Error(_) | BinaryError(_)))
        }
        reply
    }
    fn watch(&mut self, host: &impl Backend, t: &mut Tx<'_>, names: &[Vec<u8>]) -> Reply {
        for name in names {
            let key = t.key(name);
            if self.watched.contains(&key) {
                continue;
            }
            let kept = self.kept + name.len() + 2 * PER_ITEM;
            if self.watched.len() == MAX_QUEUED || kept > KEPT || !host.holds(kept) {
                return err(
                    "ERR The simulator watches at most 1000 keys with 4 MB of names, and keeps 128 MB for all connections together.",
                );
            }
            self.kept = kept;
            t.watch(&mut self.watched, key);
        }
        ok()
    }
}

#[cfg(test)]
mod tests;
