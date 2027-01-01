use super::{
    resp,
    stream::{Input, Output, Pipe},
};
use std::io;

struct Memory<'a> {
    input: &'a [u8],
    chunk: usize,
    sent: Vec<u8>,
}
impl Pipe for Memory<'_> {
    async fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        let n = buf.len().min(self.chunk).min(self.input.len());
        buf[..n].copy_from_slice(&self.input[..n]);
        self.input = &self.input[n..];
        Ok(n)
    }
    async fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        let n = buf.len().min(self.chunk);
        self.sent.extend_from_slice(&buf[..n]);
        Ok(n)
    }
}
#[tokio::test]
async fn streamed_frames_match_the_buffer_decoder() {
    let mut wire = b"*0\r\n*2\r\n$4\r\nECHO\r\n$16384\r\n".to_vec();
    wire.extend((0..resp::MAX_LINE).map(|i| i as u8));
    wire.extend_from_slice(b"\r\n*1\r\n$4\r\nPING\r\n");
    for chunk in [1, 7, 4096, resp::MAX_LINE] {
        let mut socket = Memory {
            input: &wire,
            chunk,
            sent: vec![],
        };
        let mut input = Input::new();
        let mut rest = wire.as_slice();
        while !rest.is_empty() {
            let (args, n) = resp::parse(rest).unwrap().unwrap();
            assert_eq!(input.command(&mut socket).await.unwrap(), args);
            rest = &rest[n..];
        }
        assert!(input.empty());
        assert_eq!(
            input.command(&mut socket).await.unwrap_err().kind(),
            io::ErrorKind::UnexpectedEof
        );
    }
}

#[tokio::test]
async fn truncation_is_not_a_protocol_error() {
    for (bytes, error) in [
        (b"*1\r\n$2\r\nx".as_slice(), io::ErrorKind::UnexpectedEof),
        (b"*1\r\n$1048577\r\n", io::ErrorKind::InvalidData),
        (b"*1\r\n$1\r\na!\n", io::ErrorKind::InvalidData),
        (&vec![b'x'; resp::MAX_LINE], io::ErrorKind::InvalidData),
    ] {
        let mut socket = Memory {
            input: bytes,
            chunk: 293,
            sent: vec![],
        };
        let result = Input::new().command(&mut socket).await;
        assert_eq!(result.unwrap_err().kind(), error);
    }
}

#[tokio::test]
async fn output_coalesces_pipelined_replies_and_handles_partial_writes() {
    let mut socket = Memory {
        input: b"",
        chunk: 3,
        sent: vec![],
    };
    let mut output = Output::default();
    output.write(&mut socket, b"+OK\r\n").await.unwrap();
    assert!(socket.sent.is_empty());
    let body = vec![0xff; 16385];
    output.write(&mut socket, &body).await.unwrap();
    output.write(&mut socket, b"\r\n").await.unwrap();
    output.flush(&mut socket).await.unwrap();
    assert_eq!(
        socket.sent,
        [b"+OK\r\n".as_slice(), &body, b"\r\n"].concat()
    );
}

#[tokio::test]
async fn two_admissions_share_watches_and_recheck_committed_data() {
    use super::{Connection, Node, Session, Watches, budget};
    use std::sync::Arc;
    use tenka_simulator::{NativeHost, Simulator, catalog_ports::Directory, schema};
    let host = NativeHost::default();
    let db = schema::memory(&Default::default(), &host).unwrap();
    db.execute_batch(r#"INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
        VALUES('elasticache','us-east-1','cacheCluster','','fixture','fixture',
        'arn:aws:elasticache:us-east-1:000000000000:cluster:fixture','{"Engine":"redis"}','{}',41,1)"#).unwrap();
    let token = "x".repeat(40);
    let engine = Arc::new(
        Simulator::new(host, &token, db)
            .unwrap()
            .with_local_ports(Some(Directory {
                authority: Arc::from([]),
                endpoints: Default::default(),
            })),
    );
    let (_, endpoints) = engine.redis_targets("elasticache");
    let endpoint = Arc::new(endpoints.unwrap().pop().unwrap());
    let watches = Arc::new(Watches::default());
    let port = budget::Budget::default().port();
    let pair = || {
        let permit = port.admit().unwrap();
        let session = Session::new(
            Node {
                id: endpoint.owner.seq,
                engine: endpoint.engine.clone(),
                version: endpoint.version.clone(),
                cluster: endpoint.cluster,
                port: 30001,
                secure: false,
            },
            permit.number(),
            watches.clone(),
        );
        (
            session,
            Connection {
                engine: engine.clone(),
                endpoint: endpoint.clone(),
                permit,
                login: None,
            },
        )
    };
    let mut first = pair();
    let mut second = pair();
    tokio::task::spawn_blocking(move || {
        let call = |pair: &mut (Session, Connection), line: &str| {
            let args = line
                .split_ascii_whitespace()
                .map(|s| s.as_bytes().to_vec())
                .collect();
            let reply = pair.0.answer(&mut pair.1, args);
            resp::encode(&reply, pair.0.resp3).unwrap()
        };
        for pair in [&mut first, &mut second] {
            assert_eq!(call(pair, &format!("AUTH {token}")), b"+OK\r\n");
            assert!(pair.1.permit.signed());
        }
        assert_eq!(call(&mut first, "WATCH item"), b"+OK\r\n");
        assert_eq!(call(&mut first, "MULTI"), b"+OK\r\n");
        assert_eq!(call(&mut first, "SET item discarded"), b"+QUEUED\r\n");
        assert_eq!(call(&mut second, "SET item saved"), b"+OK\r\n");
        assert_eq!(call(&mut first, "EXEC"), b"*-1\r\n");
        assert_eq!(call(&mut first, "GET item"), b"$5\r\nsaved\r\n");
    })
    .await
    .unwrap();
}
