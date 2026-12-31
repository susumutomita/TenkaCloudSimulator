# Route 53 Resolver DNS Firewall acceptance

For an isolated local environment, build the Go simulator and obtain an unmodified
official AWS Emulator binary. Verify the package signature and the version using
the [AWS installation guide](https://docs.aws.amazon.com/emulator/latest/userguide/getting-started-linux.html#to-verify-the-package-before-you-install-it-optional).
Install the repository's development SDK dependencies in a virtual environment.

Run the opt-in acceptance scenario, supplying both local executables:

```sh
python3 scripts/test-route53resolver-sdk.py dist/tenkacloud-simulator /path/to/aws-emulator
```

The script uses a new temporary home, numeric loopback HTTPS endpoints, generated
local SDK profiles and a synthetic private DNS zone. It exercises a VPC Lambda
through the existing Simulator delegation: ordinary Resolver list, allowed
resolution, ALERT and query logs, direct ALERT-to-BLOCK update, blocked resolution,
OFF, preserved log records and cleanup. It also verifies that an invalid local
identity is rejected and that the same fresh name still resolves in a separate
control VPC without a firewall association. It waits for Resolver's associations to
be active before querying. The generated profiles are never printed. The test
does not connect to AWS or use real customer names, accounts or credentials.

On official AWS Emulator 1.0.1521, the direct CloudFormation update of an existing
FirewallRuleGroup returned NotImplemented and rolled back. The script records
that failure. In an isolated diagnostic, the direct local SDK rule update
blocks a fresh synthetic name without changing the group association, records
a BLOCK log, and restores the original rule before stack cleanup. The script
also proves independent OFF-to-BLOCK and cleanup behavior, then exits nonzero. This is not a production rollout workaround and does not make
the unsupported update pass. The official Emulator owns that resource and
continues to own its CloudFormation behavior. See [issue #1420](https://github.com/susumutomita/TenkaCloudSimulator/issues/1420).

The acceptance script is not a new required CI job or a simulator runtime
dependency. The remaining limitation is not evidence that DNS Firewall works
in a live AWS account.
