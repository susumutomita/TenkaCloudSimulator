//! Both codec halves are polled together. Backpressure on output must not
//! prevent the owner from sending Close or revoking a silent channel.
use super::*;
use tokio::io::AsyncWriteExt;

async fn send(
    shared: &Shared,
    writer: &mut Codec<impl AsyncWrite + Unpin>,
    request: Write,
) -> Result<()> {
    // A single poll can dequeue several writes. Recheck after dequeue,
    // just as the native driver does after acquiring the write lock.
    if shared.finished().is_some() {
        return Err(Error::Closed);
    }
    let result = async {
        check(&shared.lifetime)?;
        tokio::time::timeout(IO_TIMEOUT, writer.write(&request.frame))
            .await
            .map_err(|_| Error::Deadline)?
    }
    .await;
    if let Err(e) = result {
        shared.finish(Err(e.clone()));
        return Err(e);
    }
    let _ = request.ack.send(());
    Ok(())
}

async fn read(
    shared: &Shared,
    reader: &mut Codec<impl AsyncRead + Unpin>,
    id: Id,
    output: &mpsc::Sender<Vec<u8>>,
) -> Result<()> {
    let ready = reader.read().await?;
    if ready.kind != Kind::Ready || ready.session != id {
        return Err(Error::Protocol);
    }
    check(&shared.lifetime)?;
    if !shared.state.send_if_modified(|state| {
        if !matches!(state,State::Starting(session) if *session==id) {
            return false;
        }
        *state = State::Ready(id);
        true
    }) {
        return Err(Error::Closed);
    }
    let mut ending = shared.ending.subscribe();
    loop {
        check(&shared.lifetime)?;
        if shared.finished().is_some() {
            return Err(Error::Closed);
        }
        let frame = reader.read().await?;
        if frame.session != id {
            return Err(Error::Protocol);
        }
        match frame.kind {
            Kind::Output => {
                tokio::select! {
                    biased;
                    result=output.send(frame.payload)=>result.map_err(|_|Error::Closed)?,
                    _=ending.wait_for(|v|*v)=>(),
                }
            }
            Kind::Exit => return check(&shared.lifetime),
            Kind::Failure => return Err(Error::Unavailable),
            _ => return Err(Error::Protocol),
        }
    }
}

async fn relay(
    shared: &Shared,
    codec: &mut Codec<impl AsyncRead + AsyncWrite + Unpin>,
    requests: &mut mpsc::Receiver<Write>,
    output: &mpsc::Sender<Vec<u8>>,
) -> Result<()> {
    let first = requests.recv().await.ok_or(Error::Closed)?;
    if first.frame.kind != Kind::Start {
        return Err(Error::Protocol);
    }
    let id = first.frame.session;
    send(shared, codec, first).await?;
    let (rx, tx) = tokio::io::split(&mut codec.stream);
    let mut reader = Codec {
        received: codec.received,
        ..Codec::new(rx)
    };
    let mut writer = Codec {
        sent: codec.sent,
        ..Codec::new(tx)
    };
    tokio::select! {
        result=read(shared,&mut reader,id,output)=>result,
        result=async{
            while let Some(request)=requests.recv().await {
                send(shared, &mut writer,request).await?;
            }
            Err(Error::Closed)
        }=>result,
    }
}

pub(super) async fn drive(
    shared: Shared,
    mut codec: Codec<impl AsyncRead + AsyncWrite + Unpin>,
    mut requests: mpsc::Receiver<Write>,
    output: mpsc::Sender<Vec<u8>>,
    cleanup: watch::Sender<Option<Result<()>>>,
) {
    let result = tokio::select! {
        biased;
        result=shared.done()=>result,
        err=interrupted(&shared.lifetime)=>Err(err),
        result=relay(&shared,&mut codec,&mut requests,&output)=>result,
    };
    shared.finish(result);
    drop(requests);
    drop(output);
    let closed = codec.stream.shutdown().await.map_err(Error::from);
    drop(codec);
    cleanup.send_replace(Some(closed));
}
