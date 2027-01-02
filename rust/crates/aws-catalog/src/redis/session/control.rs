use super::*;

impl Session {
    fn login(
        &mut self,
        host: &mut impl Backend,
        user: &[u8],
        password: &[u8],
    ) -> Result<(), Reply> {
        self.user = Some(host.login(user, password).map_err(Error)?);
        Ok(())
    }
    pub(super) fn direct(&mut self, host: &mut impl Backend, name: &str, a: &[Vec<u8>]) -> Reply {
        match name {
            "quit" => {
                self.ended = true;
                ok()
            }
            "auth" => match &a[1..] {
                [pass] => self
                    .login(host, b"default", pass)
                    .map_or_else(|r| r, |_| ok()),
                [user, pass] => self.login(host, user, pass).map_or_else(|r| r, |_| ok()),
                _ => err("ERR syntax error"),
            },
            _ => self.hello(host, a).unwrap_or_else(|r| r),
        }
    }
    fn hello(&mut self, host: &mut impl Backend, a: &[Vec<u8>]) -> Result<Reply, Reply> {
        let protocol = match a.get(1) {
            None => {
                if self.resp3 {
                    3
                } else {
                    2
                }
            }
            Some(v) => command::int(v)
                .filter(|n| matches!(n, 2 | 3))
                .ok_or_else(|| err("NOPROTO unsupported protocol version"))?,
        };
        let mut name = None;
        let mut rest = a.get(2..).unwrap_or_default();
        while let Some(first) = rest.first() {
            let option = lower(first);
            match (option.as_str(), rest) {
                ("auth", [_, user, pass, more @ ..]) => {
                    self.login(host, user, pass)?;
                    rest = more;
                }
                ("setname", [_, value, more @ ..]) => {
                    name = Some(value);
                    rest = more;
                }
                _ => {
                    return Err(Error(format!(
                        "ERR Syntax error in HELLO option '{option}'"
                    )));
                }
            }
        }
        if self.user.is_none() {
            return Err(err(
                "NOAUTH HELLO must be called with the client already authenticated, otherwise the HELLO <proto> AUTH <user> <pass> option can be used to authenticate the client and select the RESP protocol version at the same time",
            ));
        }
        if let Some(value) = name {
            self.rename(value)?
        }
        self.resp3 = protocol == 3;
        Ok(Map(vec![
            bulk("server"),
            bulk(self.node.engine.as_str()),
            bulk("version"),
            bulk(self.node.version.as_str()),
            bulk("proto"),
            Integer(protocol),
            bulk("id"),
            Integer(self.id),
            bulk("mode"),
            bulk(self.node.mode()),
            bulk("role"),
            bulk("master"),
            bulk("modules"),
            Array(vec![]),
        ]))
    }
    fn rename(&mut self, name: &[u8]) -> Result<(), Reply> {
        if name.len() > 1024 {
            return Err(err(
                "ERR The simulator keeps client names of at most 1024 bytes.",
            ));
        }
        if !name.iter().all(u8::is_ascii_graphic) {
            return Err(err(
                "ERR Client names cannot contain spaces, newlines or special characters.",
            ));
        }
        self.name = name.to_vec();
        Ok(())
    }
    pub(super) fn client(&mut self, a: &[Vec<u8>]) -> Reply {
        match (lower(&a[1]).as_str(), a.len()) {
            ("id", 2) => Integer(self.id),
            ("getname", 2) if self.name.is_empty() => Null,
            ("getname", 2) => Bulk(self.name.clone()),
            ("setname", 3) => self.rename(&a[2]).map_or_else(|r| r, |_| ok()),
            ("setinfo", 4) => ok(),
            _ => crate::redis::resp::argument_error(
                "ERR unknown subcommand '",
                &a[1],
                "' or wrong number of arguments: the simulator serves CLIENT ID, GETNAME, SETNAME and SETINFO",
            ),
        }
    }
}
