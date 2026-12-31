# Guest-only PTY relay (source prerequisite)

This program must be built into a reviewed, checksum-pinned Linux guest image.
It is not a host command runner. No installation or PTY/process execution has
been performed by this source change. Do not execute this binary on the host.

Required image inputs: `/bin/bash`, Linux PTY support, systemd, the binary at
`/usr/libexec/tenkacloud-session-relay`, the supplied service unit and root-owned
`/etc/tenkacloud/session-relay-image` containing `tenkacloud-guest-session-v1\n`.
The VM owner must add a separate fixed private virtio serial channel named
`org.tenkacloud.session.0`; the QGA channel is not reused. UserData is unchanged.

The private TCS1 framing is not the AWS ssmmessages data-channel wire protocol.
Native SSM lifecycle responses alone do not establish AWS CLI Session Manager
plugin compatibility. Guest UUID, session identity, sequence, payload, dimensions,
and a 12-hour lifetime are enforced. The host ends a session earlier, with the
sign-in of the participant. Input and output have no total limit: a guest that prints
faster than the host reads waits. A paste that the program does not read waits too;
once the buffers on the way are full, the host ends the session after 5 seconds. The shell finds the commands in `/usr/local/bin`
and `/usr/local/sbin`, where problem authors install theirs. A channel closure
kills the attached guest PTY process group, not the host or VM, also while a
program leaves its input unread. Reopening and
resuming a live PTY require retained host/guest state; they must not spawn a new
shell and call it a resumed session.

Current source still needs independent review, memory-only protocol tests and
approved image/VM qualification. Physical execution remains unverified.

A successful private session Exit is not an exit-zero relay process. After its
joined session the relay returns EOF, and main deliberately exits 1 so the
supplied Restart=on-failure service starts a fresh codec/Hello generation. This
is an image-source contract, not evidence that systemd or virtio reconnect was
executed here. The unit has no start limit, because every session ends with a restart.

A host may open the channel again when its own side of the previous session is
closed and joined. The guest need not have confirmed the exit: the relay kills
the shell when the channel closes, systemd ends what is left in its control
group and starts a new process, and only a new process begins with Hello, which
the host demands as the first frame. After an unconfirmed exit the host waits one
second before it opens the channel, so that the relay notices the closure. A
channel that is not closed never permits a new one, and the new session never
inherits the shell or the owner of the old one.
