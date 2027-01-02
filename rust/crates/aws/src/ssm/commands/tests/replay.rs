//! Three one-item pages per API. Reuse Go's source commands, clock and
//! entropy so both the returned cursor and its stored record are comparable.
use super::*;
use sha2::{Digest, Sha256};
struct Replay(i64, &'static str);
impl Host for Replay {
    fn unix_millis(&self) -> i64 {
        self.0
    }
    fn random(&self, b: &mut [u8]) -> std::result::Result<(), String> {
        assert_eq!(b.len() * 2, self.1.len());
        for (i, v) in b.iter_mut().enumerate() {
            *v = u8::from_str_radix(&self.1[i * 2..i * 2 + 2], 16).unwrap();
        }
        Ok(())
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn sleep(&self, _: Duration) -> Task {
        unreachable!()
    }
    fn spawn(&self, _: Task) {
        unreachable!()
    }
    fn log(&self, _: &str) {}
}
#[test]
fn go_recovery_and_native_command_pages() -> anyhow::Result<()> {
    let api = fixture()?;
    let s = &api.store;
    let ctx = Context::default();
    let mut owner = None;
    let mut digest = Sha256::new();
    for raw in include_str!("source.jsonl").lines() {
        let c = Command::decode(raw)?;
        owner = Some(c.authority);
        let conn = s.database().lock().unwrap();
        conn.execute(
            "INSERT INTO aws_ssm_commands VALUES(?,?)",
            params![c.command_id, raw],
        )?;
        for t in &c.targets {
            conn.execute(
                "INSERT INTO aws_ssm_command_tokens VALUES(?,?)",
                params![t.intent.token, c.command_id],
            )?;
        }
    }
    let a = owner.unwrap();
    for (native, clock, table) in [
        (
            false,
            Replay(
                1798581345903,
                "09199ba0b70ae60717f678050bd59fb1871ff6016b516bf3171229b9229088ef",
            ),
            "aws_ssm_command_pages",
        ),
        (
            true,
            Replay(
                1798581345905,
                "7a3deef37403b543c922ffa4d74d86228edbeb4f260a775460dbbf6aedaf8d40",
            ),
            "aws_ssm_native_command_pages",
        ),
    ] {
        let mut cursor = String::new();
        for _ in 0..3 {
            let filter = Filter {
                invoked_after: "2026-01-01T00:00:00.999999999Z",
                max_results: 1,
                next_token: &cursor,
            };
            let (items, next) = if native {
                s.native_list(&ctx, &clock, &a.principal, &a.region, filter)?
            } else {
                s.list(&ctx, &clock, &a, filter)?
            };
            assert_eq!(items.len(), 1);
            let raw = if native {
                encode(
                    &items
                        .iter()
                        .map(|i| wire::summary(&i.command_id, &i.request, i.requested_at))
                        .collect::<Vec<_>>(),
                )
            } else {
                encode(&items)
            };
            let (key, record): (String, String) = s.database().lock().unwrap().query_row(
                &format!("SELECT token,record FROM {table}"),
                [],
                |r| Ok((r.get(0)?, r.get(1)?)),
            )?;
            digest.update(format!("{raw}\n{next}\n{key}\n{record}\n"));
            cursor = next;
        }
        assert!(cursor.is_empty());
    }
    assert_eq!(
        digest
            .finalize()
            .iter()
            .map(|b| format!("{b:02x}"))
            .collect::<String>(),
        "99cbaac24a55310e5b3102e4fe28bfd50a1ee809115047764fa509d527072f04"
    );
    Ok(())
}
