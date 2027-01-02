use super::*;
use hyper::{server::conn::http1, service::service_fn};
use hyper_util::rt::TokioIo;
use sha2::{Digest, Sha256};
use tokio::{
    io::{AsyncReadExt, AsyncWriteExt},
    net::{TcpListener, TcpStream},
};

const HOST: &str = "000000000000.dkr.ecr.ap-northeast-1.amazonaws.com";

struct Received {
    status: u16,
    head: String,
    body: Vec<u8>,
}
impl Received {
    fn header(&self, name: &str) -> &str {
        let found = self.head.lines().find_map(|line| {
            let (key, value) = line.split_once(": ")?;
            key.eq_ignore_ascii_case(name).then_some(value)
        });
        found.unwrap_or_default()
    }
}

/// Send one request whose body can be shorter than it declares.
async fn send(port: u16, line: &str, declared: usize, parts: &[&[u8]]) -> Received {
    let mut socket = TcpStream::connect(("127.0.0.1", port)).await.unwrap();
    let head = format!(
        "{line} HTTP/1.1\r\nHost: {HOST}\r\nConnection: close\r\nContent-Length: {declared}\r\n\r\n"
    );
    socket.write_all(head.as_bytes()).await.unwrap();
    for part in parts {
        socket.write_all(part).await.unwrap();
        tokio::time::sleep(Duration::from_millis(5)).await;
    }
    if parts.iter().map(|part| part.len()).sum::<usize>() < declared {
        socket.shutdown().await.unwrap();
    }
    let mut all = Vec::new();
    let _ = socket.read_to_end(&mut all).await;
    let end = all.windows(4).position(|w| w == b"\r\n\r\n");
    let (head, body) = all.split_at(end.map_or(all.len(), |end| end + 4));
    let head = String::from_utf8(head.into()).unwrap();
    let status = head.get(9..12).and_then(|s| s.parse().ok());
    Received {
        status: status.unwrap_or_default(),
        body: body.into(),
        head,
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 1)]
async fn a_layer_goes_through_a_connection_part_by_part() {
    let host = NativeHost::default();
    let db = tenka_simulator::schema::memory(&Default::default(), &host).unwrap();
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = listener.local_addr().unwrap();
    let sim = Arc::new(Simulator::development(host, address, db).unwrap());
    let create = Request::post("/")
        .header("host", address.to_string())
        .header("content-type", "application/x-amz-json-1.1")
        .header(
            "x-amz-target",
            "AmazonEC2ContainerRegistry_V20150921.CreateRepository",
        )
        .header("x-simulator-region", "ap-northeast-1")
        .body(br#"{"repositoryName":"shop"}"#.to_vec())
        .unwrap();
    assert_eq!(sim.handle(create).status(), 200);
    let (close, closing) = watch::channel(false);
    let server = tokio::spawn(async move {
        loop {
            let (socket, _) = listener.accept().await.unwrap();
            let (sim, closing) = (sim.clone(), closing.clone());
            let service = service_fn(move |request| {
                assert!(selected(&sim, &request));
                serve(sim.clone(), closing.clone(), request)
            });
            let connection = http1::Builder::new().serve_connection(TokioIo::new(socket), service);
            tokio::spawn(connection);
        }
    });
    let port = address.port();
    let uploads = "POST /v2/shop/blobs/uploads/";
    let layer = (0..(3 << 20) + 5)
        .map(|n: u32| (n % 251) as u8)
        .collect::<Vec<_>>();
    let digest = Sha256::digest(&layer);
    let digest = digest
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect::<String>();

    let started = send(port, uploads, 0, &[]).await;
    assert_eq!(started.status, 202);
    let upload = started.header("location");
    let (first, rest) = layer.split_at(1_500_000);
    let (second, last) = rest.split_at(7);
    let sent = send(port, &format!("PATCH {upload}"), first.len(), &[first]).await;
    assert_eq!((sent.status, sent.header("range")), (202, "0-1499999"));
    let end = format!("PUT {upload}?digest=sha256:{digest}");
    let ended = send(port, &end, rest.len(), &[second, last]).await;
    assert_eq!(ended.status, 201);

    let blob = format!("GET /v2/shop/blobs/sha256:{digest}");
    let pulled = send(port, &blob, 0, &[]).await;
    assert_eq!(pulled.header("content-length"), layer.len().to_string());
    assert!(pulled.body == layer);

    // A body that ends early does not finish its upload.
    let started = send(port, uploads, 0, &[]).await;
    let upload = started.header("location");
    let end = format!("PUT {upload}?digest=sha256:{digest}");
    let cut = send(port, &end, layer.len() + 1, &[&layer]).await;
    assert_ne!(cut.status, 201);
    let status = send(port, &format!("GET {upload}"), 0, &[]).await;
    assert_eq!(status.status, 204);

    server.abort();
    let _ = server.await;
    tokio::time::timeout(Duration::from_secs(5), close.closed())
        .await
        .expect("no job keeps the simulator open");
}
