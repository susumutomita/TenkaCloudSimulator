# AWS CloudShell

A participant gets a shell in the browser, with an AWS CLI that is signed in with
their own role, as with
[AWS CloudShell](https://docs.aws.amazon.com/cloudshell/latest/userguide/welcome.html).
Nothing is installed on their computer. The shell runs in a virtual machine of the
[Battle runtime](start.md), so the simulator needs a battle bundle with a session
image. Without one, CloudShell answers 501.

The button **CloudShell** in the top bar of the console opens it, for a participant.
A host sees `cloudshell` in `consoleHandoff.services` of the capabilities where it is
available.

## Who may open it

CloudShell is for a [console sign-in of a participant](console-sessions.md#participant-sts-console-handoff-version-1).
A host signs `{"CloudShell":true,"Region":"us-east-1"}` for a sign-in that opens
CloudShell and nothing else. As the icon is on every page of the AWS console, the
other sign-ins from a handoff code (a parameter, an instance, an inventory) have
CloudShell too, in their region. An access token has no role, so it does not.

The policy of the role decides, each time:

| To | Actions |
| --- | --- |
| Open | `cloudshell:CreateEnvironment` on `*`; `GetEnvironmentStatus`, `StartEnvironment` and `CreateSession` on the environment |
| Have credentials in the AWS CLI | `cloudshell:PutCredentials` on the environment |
| Stop | `cloudshell:GetEnvironmentStatus` and `StopEnvironment` on the environment |

The environment is `arn:aws:cloudshell:<region>:000000000000:environment/<ID>`. The ID
stays the same for a role session and a region. `AWSCloudShellFullAccess` is not in
the simulator, so write the actions, or `cloudshell:*`, in a policy of the role. A
policy with the conditions `cloudshell:VpcIds`, `SubnetIds` or `SecurityGroupIds` is
refused, because an environment in a VPC does not exist here.

## What is in it

Amazon Linux 2023 from the bundle, a login shell of `cloudshell-user` who may use
`sudo`, and the AWS CLI. The AWS CLI needs no `aws configure`:

- Its credentials come from the metadata address and are a second key for the role
  session that signed in: `aws sts get-caller-identity` shows the same ARN. They end
  with the console sign-in, with the machine, and with that role session.
- `AWS_ENDPOINT_URL` is `http://169.254.169.254`, which
  [answers signed requests](ec2-instance-role.md#the-aws-api) to every service that a
  role session can use. `AWS_REGION` is the region of the console.
- The Session Manager plugin of AWS is there too. `aws ssm start-session --target <instance ID>`
  opens a [shell on a virtual machine](ssm-terminal.md#with-the-aws-cli) of the stack, if
  the role may, and `exit` comes back to CloudShell.

The machine is in no VPC. It reaches nothing but that address: no Internet, no other
machine, not the host. The operator's API and the console handoffs do not answer there.
No operation of Amazon EC2 or Systems Manager shows the machine.

## How long it lasts

- One simulator belongs to one team and has one machine for CloudShell, beside that of
  the stack. It needs 1 GiB of memory more, and a copy of the image on the disk.
- Everybody with the same role session shares the environment and its terminal:
  each page shows all output, and each may type. Another role, or the same one in
  another region, gets 423 while a page is open. Ten seconds after the last page has
  closed, it may take over, and gets a new machine.
- The shell goes on when the page closes. A page that opens it again gets the last
  256 KiB of the output. `exit` ends the shell, and the next page starts another.
- The machine stops after 20 minutes without input, after 12 hours, on request, and with
  the simulator.
- **Nothing is kept.** The disk of the machine is deleted when it stops. AWS keeps 1 GB of
  the home directory.
- The end of a sign-in, also by sign-out, closes its page and ends its credentials. The
  shell goes on for the other sign-ins of the same role session, until it stops.

A start took about 90 seconds where the machine is emulated without KVM.

## The page

- The status, the region and the menu **Actions** with **Restart** and **Stop** are above
  the terminal. Both end the shell of everybody with the role and delete its files.
- The page draws the terminal with [xterm.js](https://xtermjs.org/), so colours, `vim`,
  `less` and the mouse work. A link in the output does not open. Two open pages show the
  same shell, and both answer when a program asks the terminal a question.
- With a selection, Ctrl+C copies. Without one it stops the program. Ctrl+V pastes, up to
  64 KiB at once.
- Tab goes to the shell. After Ctrl+M, or with the switch below the terminal, it moves the
  focus on the page, as in
  [AWS CloudShell](https://docs.aws.amazon.com/cloudshell/latest/userguide/accessibility-feature-aws-cloudshell.html).
  Another switch makes the output readable for a screen reader.
- The end of the shell, of the machine or of the sign-in is shown with what to do next.
  The button that opens the shell again has the focus, so Enter is enough.

## The calls of the page

AWS publishes no API of CloudShell, so these are of this simulator only. All need the
cookie of the sign-in, and the last three the `Origin` of the console.

| Call | Answer |
| --- | --- |
| `GET /_simulator/v1/cloudshell` | `{"EnvironmentId","Region","Status","Reason","SignedIn"}` |
| `POST /_simulator/v1/cloudshell` | The same. It starts the machine, or signs this page in to the one that runs. Ask again while `Status` is `CREATING` or `SUSPENDING` |
| `DELETE /_simulator/v1/cloudshell` | The same. It stops the machine |
| `GET /_simulator/v1/cloudshell/channel` | A WebSocket with the messages of the [terminal](ssm-terminal.md). The first one is `{"type":"open","rows":40,"cols":120}`, without a token. Output before `ready` is what the terminal showed earlier: a page does not answer the questions in it |

`Status` is `CREATING`, `RUNNING`, `SUSPENDING`, `SUSPENDED` or `FAILED`. `Reason` says
why it stopped: `idle`, `requested`, `ended` or `failed`. `SignedIn` is false without
`cloudshell:PutCredentials`. 403 names the action that the role lacks.

The order of these steps is in the model
[`CloudShellEnvironment`](../formal/CloudShellEnvironment.tla).

## Not supported

- Files that stay, the upload and download of files, tabs, split panes, themes, and a
  terminal at the bottom of the other pages.
- Git, Docker, Node.js and `jq`, unless the image of the bundle has them.
- An environment in a VPC, and the actions of AWS CloudShell in other tools.
- More than about 20 MiB in a minute between the machine and the AWS API.
