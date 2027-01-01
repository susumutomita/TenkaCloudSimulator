//! Cluster descriptions are local to the one node shared by every shard.
use super::{
    command::{self, int},
    resp::Reply::{self, *},
    strings::{err, ok},
};
pub const CROSS_SLOT: &str = "CROSSSLOT Keys in request don't hash to the same slot";
pub fn slot(key: &[u8]) -> u16 {
    let key = key
        .iter()
        .position(|b| *b == b'{')
        .map(|i| &key[i + 1..])
        .and_then(|rest| rest.iter().position(|b| *b == b'}').map(|i| &rest[..i]))
        .filter(|tag| !tag.is_empty())
        .unwrap_or(key);
    let mut crc = 0u16;
    for &b in key {
        crc ^= u16::from(b) << 8;
        for _ in 0..8 {
            crc = (crc << 1) ^ if crc & 0x8000 == 0 { 0 } else { 0x1021 };
        }
    }
    crc % 16384
}
pub fn one_slot<'a>(keys: impl IntoIterator<Item = &'a [u8]>) -> bool {
    let mut slots = keys.into_iter().map(slot);
    let Some(first) = slots.next() else {
        return true;
    };
    slots.all(|n| n == first)
}
pub fn bulk(s: impl Into<Vec<u8>>) -> Reply {
    Bulk(s.into())
}
pub struct Node {
    pub id: i64,
    pub engine: String,
    pub version: String,
    pub port: u16,
    pub cluster: bool,
    pub secure: bool,
}
impl Node {
    pub fn mode(&self) -> &'static str {
        if self.cluster {
            "cluster"
        } else {
            "standalone"
        }
    }
    pub fn info(&self) -> Reply {
        bulk(format!(
            "# Server\r\nserver_name:{}\r\nredis_version:{}\r\nredis_mode:{}\r\n\r\n# Replication\r\nrole:master\r\nconnected_slaves:0\r\n\r\n# Cluster\r\ncluster_enabled:{}\r\n",
            self.engine,
            self.version,
            self.mode(),
            u8::from(self.cluster)
        ))
    }
    pub fn cluster(&self, args: &[Vec<u8>]) -> Reply {
        if !self.cluster {
            return err("ERR This instance has cluster support disabled");
        }
        let host = "127.0.0.1";
        let port = i64::from(self.port);
        let id = format!("{:040x}", self.id);
        match (args[1].to_ascii_lowercase().as_slice(), args.len()) {
            (b"slots", 2) => Array(vec![Array(vec![
                Integer(0),
                Integer(16383),
                Array(vec![bulk(host), Integer(port), bulk(id), Array(vec![])]),
            ])]),
            (b"shards", 2) => Array(vec![Map(vec![
                bulk("slots"),
                Array(vec![Integer(0), Integer(16383)]),
                bulk("nodes"),
                Array(vec![Map(vec![
                    bulk("id"),
                    bulk(id),
                    bulk(if self.secure { "tls-port" } else { "port" }),
                    Integer(port),
                    bulk("ip"),
                    bulk(host),
                    bulk("endpoint"),
                    bulk(host),
                    bulk("role"),
                    bulk("master"),
                    bulk("replication-offset"),
                    Integer(0),
                    bulk("health"),
                    bulk("online"),
                ])]),
            ])]),
            (b"nodes", 2) => bulk(format!(
                "{id} {host}:{port}@0 myself,master - 0 0 1 connected 0-16383\n"
            )),
            (b"info", 2) => bulk(
                "cluster_enabled:1\r\ncluster_state:ok\r\ncluster_slots_assigned:16384\r\ncluster_slots_ok:16384\r\ncluster_slots_pfail:0\r\ncluster_slots_fail:0\r\ncluster_known_nodes:1\r\ncluster_size:1\r\ncluster_current_epoch:1\r\ncluster_my_epoch:1\r\n",
            ),
            (b"myid", 2) => bulk(id),
            (b"keyslot", 3) => Integer(slot(&args[2]).into()),
            _ => crate::redis::resp::argument_error(
                "ERR unknown subcommand '",
                &args[1],
                "' or wrong number of arguments: the simulator serves CLUSTER SLOTS, SHARDS, NODES, INFO, MYID and KEYSLOT",
            ),
        }
    }
    pub fn select(&self, db: &mut i64, index: &[u8]) -> Reply {
        match int(index) {
            None => err(command::NOT_INTEGER),
            Some(n) if self.cluster && n != 0 => err("ERR SELECT is not allowed in cluster mode"),
            Some(n @ 0..=15) => {
                *db = n;
                ok()
            }
            _ => err("ERR DB index is out of range"),
        }
    }
}
