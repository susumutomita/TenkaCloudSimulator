# Local participant guest sessions

The opt-in Battle runtime can expose a participant-scoped guest terminal when
`sessionImageSha256` is configured. The pin must equal the verified bundle's
selected BaseDisk SHA-256. The guest image must actually contain the private
relay: a pin or configuration flag is not a successful guest handshake. Default
native API mode does not start a VM or enable this transport.

A participant requests a terminal code from the Host's authenticated credentials
page. The Host uses the current job's participant viewer role, not the deploy
role or operator token, to sign a target-bound handoff. Copy the one-use code,
open the token-free Simulator terminal page, and paste the code into its form.
This is a manual handoff, not automatic sign-in. (A console opened with an
`{InstanceId, Region}` handoff is the other entry: its participant signs in to
the console automatically and starts the same terminal from Systems Manager →
Session Manager, with no pasted code. See [console sessions](console-sessions.md).
Both entries use one session store, one target-bound policy check and the same
limits.) The form redeems by same-origin
POST and redirects to a clean console URL. Codes are not query parameters.

The resulting HttpOnly, SameSite=Strict cookie is separate from the existing
parameter-console cookie. It authenticates only this terminal's target, region
and original participant session. It cannot call generic AWS or identity APIs.
Role deletion, policy changes, session expiration and target replacement remain
subject to native authority checks. Sign out, in both entries, revokes the
cookie and disconnects the open terminals of the browser. Disconnect/sign-out does not claim guest
PTY termination; use Terminate for that operation. A new console handoff in the
same browser leaves a terminal of the console alone; the end of the new sign-in, by
sign-out or in time, disconnects it too, also when a third one has replaced it. A
sign-in with a token, or a new pasted code, disconnects the terminal of the old one.

AWS allows several sessions on one instance. The relay in the guest has one
channel, so the Simulator serves one session per instance at a time:

| Earlier session on the instance | A new Start |
| --- | --- |
| Its page is open | refused with `TargetNotConnected`; the terminal page says that another terminal is open |
| Its page was closed or lost its connection | ends it and starts, at once for the same participant session, and 10 seconds later for another one. A connection that breaks without a close is noticed after at most 60 seconds |
| `exit` in the shell, an expired sign-in, or a fault of the channel | starts |

The shell is that of `root`. In AWS it is that of `ssm-user`, who may use `sudo`.

A session lasts as long as the sign-in that opened it. When the guest does not
confirm the end of a shell, the session is recorded as `failed` instead of
`terminated`, and the relay ends the shell because its channel closed. A channel
that the Simulator could not close keeps the instance busy until it is closed.

The browser explicitly starts or resumes a session. A one-time data-channel
token is sent in the first WebSocket frame, never in the URL. The server verifies
same-origin access and original participant identity before consuming it. Input,
resize and output use a bounded Simulator-specific JSON WebSocket protocol. The AWS
CLI uses that of AWS ([below](#with-the-aws-cli)). Both use the same session store,
policy checks and limits.

## With the AWS CLI

`aws ssm start-session --target <instance ID>` opens a shell with the unchanged AWS CLI
and the
[Session Manager plugin](https://docs.aws.amazon.com/systems-manager/latest/userguide/session-manager-working-with-install-plugin.html)
of AWS. [CloudShell](cloudshell.md) has both, and needs no setting. On another computer,
use the credentials of a role session, and name the host of the Simulator to the plugin,
which otherwise connects only to names of AWS:

```bash
export AWS_ENDPOINT_URL=http://127.0.0.1:4566 AWS_SSM_PLUGIN_ADDITIONAL_STREAM_HOSTS=127.0.0.1
aws ssm start-session --target i-0123456789abcdef0
```

- A signed `StartSession` or `ResumeSession` answers with the `StreamUrl`
  `ws://<host of the request>/v1/data-channel/<session ID>?role=publish_subscribe`.
- The plugin signs that request for `ssmmessages`. The role session must be the one that
  started the session, and needs `ssmmessages:OpenDataChannel`. The token opens it once.
  A plugin that does not sign is refused.
- The messages are those of the
  [published source of the plugin](https://github.com/aws/session-manager-plugin/tree/51c5a46755fc4c41e13e7fe30e0cc94008973c24/src).
  After a broken connection the plugin resumes the session. As long as the shell runs,
  no output is lost, repeated or put in another order. The same holds for what you typed,
  but when you press a key while the connection is down, the plugin can end instead.
- `exit` in the shell or `~.` ends the session.
- Only the shell document works. Port forwarding, `AWS-StartInteractiveCommand`,
  `AWS-StartSSHSession` and encryption with a KMS key do not.

It was tried with version 1.2.936.0 of the plugin.

## The terminal in the console

The browser draws the output with [xterm.js](https://xtermjs.org/): colours, the cursor
and full-screen programs work, and nothing in the output becomes HTML. A link in it does
not open. The keys are those of [CloudShell](cloudshell.md#the-page).
Input is bounded to 8 KiB per message and resize to 300 rows by 500 columns. The
page keeps the last 5,000 lines of the output. A program that prints faster than the page
reads waits, as in front of any terminal. Fragmented, unmasked or oversized WebSocket
messages are refused. Idle channels disconnect and require explicit resume; no
automatic Start retry can create another guest PTY after an uncertain response.
