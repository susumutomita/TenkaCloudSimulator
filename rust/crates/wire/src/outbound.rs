//! One plain HTTP/1.1 request on a connection that its owner has opened, such
//! as that to a port of a virtual machine. Nothing here opens an address.
use http::{HeaderValue, Request, Response, header};
use http_body_util::{BodyExt, Full, Limited};
use hyper::{body::Bytes, client::conn::http1};
use hyper_util::rt::TokioIo;
use tokio::io::{AsyncRead, AsyncWrite};

const HEAD: usize = 32 << 10;

#[derive(Debug)]
pub enum Error {
    /// It is not HTTP, changes the protocol, or is larger than allowed.
    Answer,
    Connection(hyper::Error),
}
impl From<hyper::Error> for Error {
    fn from(e: hyper::Error) -> Self {
        match e.is_parse() {
            true => Self::Answer,
            false => Self::Connection(e),
        }
    }
}

/// The request has its path as the address and names its host in a header. The
/// connection ends with the answer.
pub async fn exchange(
    stream: impl AsyncRead + AsyncWrite + Unpin,
    mut request: Request<Vec<u8>>,
    limit: usize,
) -> Result<Response<Vec<u8>>, Error> {
    let close = HeaderValue::from_static("close");
    request.headers_mut().insert(header::CONNECTION, close);
    let (mut sender, connection) = http1::Builder::new()
        .max_buf_size(HEAD)
        .title_case_headers(true)
        .handshake(TokioIo::new(stream))
        .await?;
    let answer = async {
        let request = request.map(|body| Full::new(Bytes::from(body)));
        let (parts, body) = sender.send_request(request).await?.into_parts();
        if parts.status.is_informational() {
            return Err(Error::Answer);
        }
        let body = Limited::new(body, limit).collect().await;
        let body = body.map_err(|e| match e.downcast::<hyper::Error>() {
            Ok(e) => (*e).into(),
            Err(_) => Error::Answer,
        })?;
        Ok(Response::from_parts(parts, body.to_bytes().into()))
    };
    // It moves the bytes. Its error reaches the answer too.
    let moved = async {
        let _ = connection.await;
        std::future::pending().await
    };
    tokio::select! {
        answer = answer => answer,
        never = moved => never,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use tokio::io::{AsyncReadExt, AsyncWriteExt};

    async fn ask(
        request: Request<Vec<u8>>,
        answer: &'static [u8],
    ) -> (String, Result<Response<Vec<u8>>, Error>) {
        let (ours, mut theirs) = tokio::io::duplex(1 << 16);
        let server = async move {
            let mut seen = vec![0; 4096];
            let n = theirs.read(&mut seen).await.unwrap();
            theirs.write_all(answer).await.unwrap();
            String::from_utf8_lossy(&seen[..n]).into_owned()
        };
        tokio::join!(server, exchange(ours, request, 8))
    }

    #[tokio::test]
    async fn passes_a_request_and_only_a_final_answer() {
        let request = || {
            Request::post("/a%2Fb?x=1&x=2")
                .header("host", "instance:8080")
                .header("x-app", "1")
                .body(b"{}".to_vec())
                .unwrap()
        };
        let (seen, answer) = ask(
            request(),
            b"HTTP/1.1 418 Odd\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n0\r\n\r\n",
        )
        .await;
        assert_eq!(
            seen,
            "POST /a%2Fb?x=1&x=2 HTTP/1.1\r\nHost: instance:8080\r\nX-App: 1\r\nConnection: close\r\nContent-Length: 2\r\n\r\n{}"
        );
        let answer = answer.unwrap();
        assert_eq!(
            (answer.status().as_u16(), &answer.body()[..]),
            (418, &b"abc"[..])
        );
        // Without a length the end of the connection ends the body.
        let (_, answer) = ask(request(), b"HTTP/1.1 200 OK\r\n\r\nabcdefgh").await;
        assert_eq!(answer.unwrap().body(), b"abcdefgh");
        for bad in [
            &b"HTTP/1.1 200 OK\r\n\r\nabcdefghi"[..],
            b"HTTP/1.1 099 Odd\r\nContent-Length: 0\r\n\r\n",
            b"HTTP/1.1 101 Switching Protocols\r\nUpgrade: x\r\nConnection: upgrade\r\n\r\n",
        ] {
            assert!(matches!(ask(request(), bad).await.1, Err(Error::Answer)));
        }
        let (_, answer) = ask(request(), b"").await;
        assert!(matches!(answer, Err(Error::Connection(_))));
        let cut = b"HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nabc";
        assert!(matches!(
            ask(request(), cut).await.1,
            Err(Error::Connection(_))
        ));
    }
}
