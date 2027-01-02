//! What the operator's worker may answer, and that a wrong answer ends its use.
#![expect(
    clippy::disallowed_methods,
    reason = "the worker needs a thread of its own"
)]
use super::*;
use crate::NativeHost;

/// Read one job from the worker's side, answer it with the bytes that `reply`
/// makes of the name, and return the size field of the job.
fn worker(mut socket: &UnixStream, reply: &dyn Fn(&[u8]) -> Vec<u8>) -> u32 {
    let mut head = [0; 20];
    socket.read_exact(&mut head).unwrap();
    let size = u32::from_be_bytes(*head.last_chunk().unwrap());
    let mut archive = vec![0; (size & !(CALLS | INSTALL)) as usize];
    socket.read_exact(&mut archive).unwrap();
    assert_eq!(archive, b"archive");
    socket.write_all(&reply(&head[..16])).unwrap();
    size
}

fn status(name: &[u8], status: u16) -> Vec<u8> {
    [name, &status.to_be_bytes()].concat()
}

#[test]
fn a_worker_reports_how_a_job_ended_and_calls_services() {
    let host = NativeHost::default();
    let job = |has_install| Job {
        region: "us-east-1".into(),
        id: "p:1".into(),
        end: 0,
        archive: Some(b"archive".to_vec()),
        has_install,
    };
    let (ours, theirs) = UnixStream::pair().unwrap();
    let channel = Channel::new(ours);
    let run = |install,
               call: Option<&dyn Fn(&Frame) -> Answer>,
               reply: &(dyn Fn(&[u8]) -> Vec<u8> + Sync)| {
        std::thread::scope(|scope| {
            let size = scope.spawn(|| worker(&theirs, reply));
            let exit = channel.run(&host, &job(install), call);
            (exit, size.join().unwrap() - 7)
        })
    };
    for (code, install, exit) in [
        (0, false, Exit::Build(0)),
        (255, true, Exit::Build(255)),
        (256, false, Exit::Lost),
        (515, true, Exit::Install(3)),
        // Nothing was installed, so nothing of it can have failed.
        (515, false, Exit::Lost),
        (512, true, Exit::Lost),
        (768, true, Exit::Lost),
    ] {
        let flags = if install { INSTALL } else { 0 };
        let seen = run(install, None, &|name| status(name, code));
        assert_eq!(seen, (exit, flags), "{code}");
    }

    let call = |frame: &Frame| {
        let Frame {
            region,
            service,
            target,
            payload,
        } = frame;
        assert_eq!(
            [region, service, target],
            ["eu-west-1", "ssm", "AmazonSSM.GetParameter"]
        );
        assert_eq!(payload, b"{\n}");
        (200, b"{}".to_vec())
    };
    let frame = b"eu-west-1\nssm\nAmazonSSM.GetParameter\n{\n}";
    let asks = |name: &[u8]| {
        let size = u32::try_from(frame.len()).unwrap().to_be_bytes();
        [&status(name, CALL), &size[..], frame, &status(name, 0)].concat()
    };
    assert_eq!(run(false, Some(&call), &asks), (Exit::Build(0), CALLS));
    let mut answer = [0; 8];
    (&theirs).read_exact(&mut answer).unwrap();
    assert_eq!(answer, *b"\x00\xc8\x00\x00\x00\x02{}");

    // A worker that names another job gets no further one.
    assert_eq!(run(false, None, &|_| status(&[0; 16], 0)), (Exit::Lost, 0));
    assert_eq!(channel.run(&host, &job(false), None), Exit::Lost);
    assert_eq!((&theirs).read(&mut answer).unwrap(), 0);
}
