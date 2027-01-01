//! Feed Go's synthetic clock, entropy, request and held leases to Send.
//! All results and rows are compared byte-for-byte without rewriting them.
use super::*;
use sha2::{Digest, Sha256};

const FIRST: &str = r#"{"CommandId":"ac05d0d9-a18c-49ac-9c77-c17d4d51f1bf","Authority":{"Account":"000000000000","Region":"us-east-1","Principal":"organizer","Deployment":"stack:incarnation-1"},"Request":{"DocumentName":"AWS-RunShellScript","InstanceIds":["i-00","i-01"],"Parameters":{"commands":["printf hello"]},"Comment":"operation-1","TimeoutSeconds":30},"RequestedAt":1798580962294,"Targets":[{"Lease":{"Owner":{"Account":"000000000000","Region":"us-east-1","Instance":"i-00","Deployment":"stack:incarnation-1","ProfileName":"","ProfileID":""},"Intent":{"Fence":"736ba7c85ef4e360f40ad4465368a131fbd44c33852a33eac33adcfb49740c30","Operation":1,"Action":"acquire","Lease":"guest-736ba7c85ef4e360f40ad4465368a131fbd44c33852a33eac33adcfb49740c30"},"State":"held"},"Intent":{"Token":"c6681900eb1efa942aca0798bc6438427130ce4f718f5f4015cd4e313313a386","Command":"ac05d0d9-a18c-49ac-9c77-c17d4d51f1bf","Lease":"guest-736ba7c85ef4e360f40ad4465368a131fbd44c33852a33eac33adcfb49740c30","LeaseFence":"736ba7c85ef4e360f40ad4465368a131fbd44c33852a33eac33adcfb49740c30","Request":"4554c978bb09a38566f2629e3a92d1fe68867ded539fc8acc3978fb3e1d785be","ScriptJSON":"[\"printf hello\"]","TimeoutSeconds":30,"RequestedAt":1798580962294},"Observation":{"Intent":{"Token":"c6681900eb1efa942aca0798bc6438427130ce4f718f5f4015cd4e313313a386","Command":"ac05d0d9-a18c-49ac-9c77-c17d4d51f1bf","Lease":"guest-736ba7c85ef4e360f40ad4465368a131fbd44c33852a33eac33adcfb49740c30","LeaseFence":"736ba7c85ef4e360f40ad4465368a131fbd44c33852a33eac33adcfb49740c30","Request":"4554c978bb09a38566f2629e3a92d1fe68867ded539fc8acc3978fb3e1d785be","ScriptJSON":"[\"printf hello\"]","TimeoutSeconds":30,"RequestedAt":1798580962294},"State":"Unknown","StartedAt":0,"FinishedAt":0,"ExitCode":0,"Stdout":"","Stderr":"","OutputTruncated":false,"CleanupRequired":false}},{"Lease":{"Owner":{"Account":"000000000000","Region":"us-east-1","Instance":"i-01","Deployment":"stack:incarnation-1","ProfileName":"","ProfileID":""},"Intent":{"Fence":"8eb833e840318b6de985ca6cb9ffb84bfd156ea9a34805b08bc0bc5ae0ea4ccc","Operation":1,"Action":"acquire","Lease":"guest-8eb833e840318b6de985ca6cb9ffb84bfd156ea9a34805b08bc0bc5ae0ea4ccc"},"State":"held"},"Intent":{"Token":"c226678056b82aee4fe1c5d899d1cfe90a6d4eb25568c7af233339f6f6c4340e","Command":"ac05d0d9-a18c-49ac-9c77-c17d4d51f1bf","Lease":"guest-8eb833e840318b6de985ca6cb9ffb84bfd156ea9a34805b08bc0bc5ae0ea4ccc","LeaseFence":"8eb833e840318b6de985ca6cb9ffb84bfd156ea9a34805b08bc0bc5ae0ea4ccc","Request":"4554c978bb09a38566f2629e3a92d1fe68867ded539fc8acc3978fb3e1d785be","ScriptJSON":"[\"printf hello\"]","TimeoutSeconds":30,"RequestedAt":1798580962294},"Observation":{"Intent":{"Token":"c226678056b82aee4fe1c5d899d1cfe90a6d4eb25568c7af233339f6f6c4340e","Command":"ac05d0d9-a18c-49ac-9c77-c17d4d51f1bf","Lease":"guest-8eb833e840318b6de985ca6cb9ffb84bfd156ea9a34805b08bc0bc5ae0ea4ccc","LeaseFence":"8eb833e840318b6de985ca6cb9ffb84bfd156ea9a34805b08bc0bc5ae0ea4ccc","Request":"4554c978bb09a38566f2629e3a92d1fe68867ded539fc8acc3978fb3e1d785be","ScriptJSON":"[\"printf hello\"]","TimeoutSeconds":30,"RequestedAt":1798580962294},"State":"Unknown","StartedAt":0,"FinishedAt":0,"ExitCode":0,"Stdout":"","Stderr":"","OutputTruncated":false,"CleanupRequired":false}}]}"#;
const HASH: &str = "6bdea5eecd5dd049d8f19e120d64d870baf33598dcd4283d54817145f7151c2a";
struct Replay {
    now: i64,
    draws: std::sync::Mutex<std::collections::VecDeque<String>>,
}
impl Host for Replay {
    fn unix_millis(&self) -> i64 {
        self.now
    }
    fn random(&self, buf: &mut [u8]) -> std::result::Result<(), String> {
        let raw = self.draws.lock().unwrap().pop_front().unwrap();
        assert_eq!(raw.len(), buf.len() * 2);
        for (index, v) in buf.iter_mut().enumerate() {
            *v = u8::from_str_radix(&raw[index * 2..index * 2 + 2], 16).unwrap();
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
#[tokio::test]
async fn go_two_target_send_and_reconcile() -> Result<()> {
    let input = Command::decode(FIRST)?;
    let clock = Replay {
        now: input.requested_at,
        draws: std::sync::Mutex::new(
            std::iter::once(input.command_id.replace('-', ""))
                .chain(input.targets.iter().map(|t| t.intent.token.clone()))
                .collect(),
        ),
    };
    let (s, _, _, _) = setup();
    let leases: Vec<_> = input.targets.iter().map(|t| t.lease.clone()).collect();
    {
        let conn = s.db.lock().unwrap();
        conn.execute("DELETE FROM aws_ec2_guest_leases", [])?;
        for l in &leases {
            conn.execute(
                "INSERT INTO aws_ec2_guest_leases VALUES(?,?,?,?,?)",
                params![
                    l.owner.account,
                    l.owner.region,
                    l.owner.instance,
                    lease::canonical(l)?,
                    l.intent.lease
                ],
            )?;
        }
    }
    let mut digest = Sha256::new();
    let mut capture = |c: &Command| -> Result<()> {
        let db = s.db.lock().unwrap();
        let (id, record): (String, String) =
            db.query_row("SELECT id,record FROM aws_ssm_commands", [], |r| {
                Ok((r.get(0)?, r.get(1)?))
            })?;
        digest.update(format!("{}\n{id}\n{record}\n", lease::canonical(c)?));
        let mut stmt =
            db.prepare("SELECT token,command_id FROM aws_ssm_command_tokens ORDER BY token")?;
        let mut rows = stmt.query([])?;
        while let Some(row) = rows.next()? {
            digest.update(format!(
                "{}\n{}\n",
                row.get::<_, String>(0)?,
                row.get::<_, String>(1)?
            ));
        }
        Ok(())
    };
    let ctx = Context::default();
    let c = s
        .send(&ctx, &clock, input.authority, input.request, leases)
        .await?;
    capture(&c)?;
    for target in &c.targets {
        capture(
            &s.reconcile(
                &ctx,
                &clock,
                &c.authority,
                &c.command_id,
                &target.lease.owner.instance,
            )
            .await?,
        )?;
    }
    assert_eq!(
        digest
            .finalize()
            .iter()
            .map(|b| format!("{b:02x}"))
            .collect::<String>(),
        HASH
    );
    Ok(())
}
