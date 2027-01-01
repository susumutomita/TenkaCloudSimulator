//! The lifecycle owner must supply an independently authorized private
//! transport. UUID matching alone cannot establish ownership or liveness.
use super::{prepare::Prepared, recover::Recovered};
use crate::{qga, qmp};
use tokio::io::{AsyncRead, AsyncWrite};

impl Prepared {
    /// Consume the transport even if the peer reports a different UUID.
    pub async fn open_control(
        &self,
        ctx: &qga::Context,
        transport: impl AsyncRead + AsyncWrite + Unpin + Send + 'static,
        options: qmp::Options,
    ) -> qmp::Result<qmp::Client> {
        bind(ctx, transport, &self.record().uuid, options).await
    }
}

impl Recovered {
    /// No socket discovery, process operations or lease transitions.
    pub async fn open_control(
        &self,
        ctx: &qga::Context,
        transport: impl AsyncRead + AsyncWrite + Unpin + Send + 'static,
        options: qmp::Options,
    ) -> qmp::Result<qmp::Client> {
        bind(ctx, transport, &self.record().uuid, options).await
    }
}

async fn bind(
    ctx: &qga::Context,
    transport: impl AsyncRead + AsyncWrite + Unpin + Send + 'static,
    uuid: &str,
    options: qmp::Options,
) -> qmp::Result<qmp::Client> {
    let scope = ctx.deadline().map(qmp::Context::until).unwrap_or_default();
    tokio::select! {
        biased;
        _ = ctx.cancelled() => Err(match ctx.check() {
            Err(qga::Error::Deadline) => qmp::Error::Deadline,
            _ => qmp::Error::Cancelled,
        }),
        result = qmp::Client::new(&scope, transport, uuid, options) => result,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use tokio::io::{AsyncReadExt, AsyncWriteExt, duplex};

    #[tokio::test]
    async fn binds_only_expected_vm() {
        let (dir, record) = super::super::recover::tests::fixture();
        let ctx = qga::Context::default();
        let vm = super::super::recover::inspect_prepared(&ctx, dir.path(), &record).unwrap();
        let expected = record.uuid.as_str();
        for uuid in [expected, "00000000-0000-4000-8000-000000000000"] {
            let (transport, mut peer) = duplex(1024);
            let greeting = r#"{"QMP":{"version":{"qemu":{"major":10,"minor":0,"micro":0},"package":""},"capabilities":[]}}"#;
            let replies = format!(
                "{greeting}\n{{\"return\":{{}},\"id\":1}}\n{{\"return\":{{\"UUID\":\"{uuid}\"}},\"id\":2}}\n"
            );
            peer.write_all(replies.as_bytes()).await.unwrap();
            let result = vm
                .open_control(&ctx, transport, qmp::Options::default())
                .await;
            if uuid == expected {
                result.unwrap().close().await.unwrap();
            } else {
                assert!(matches!(result, Err(qmp::Error::Identity)));
            }
            let mut commands = String::new();
            peer.read_to_string(&mut commands).await.unwrap();
            assert_eq!(
                commands,
                "{\"execute\":\"qmp_capabilities\",\"id\":1}\n{\"execute\":\"query-uuid\",\"id\":2}\n"
            );
        }
    }

    #[tokio::test]
    async fn cancelled_control_consumes_stream_without_starting() {
        let (transport, mut peer) = duplex(1024);
        let ctx = qga::Context::default();
        ctx.cancel();
        let result = bind(
            &ctx,
            transport,
            "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
            qmp::Options::default(),
        )
        .await;
        assert!(matches!(result, Err(qmp::Error::Cancelled)));
        assert_eq!(peer.read(&mut [0]).await.unwrap(), 0);
    }

    #[tokio::test(start_paused = true)]
    async fn owner_deadline_interrupts_silent_transport() {
        let (transport, mut peer) = duplex(1024);
        let ctx =
            qga::Context::until(tokio::time::Instant::now() + std::time::Duration::from_millis(20));
        let result = bind(
            &ctx,
            transport,
            "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
            qmp::Options::default(),
        )
        .await;
        assert!(matches!(result, Err(qmp::Error::Deadline)));
        assert_eq!(peer.read(&mut [0]).await.unwrap(), 0);
    }
}
