# Amazon MQ

Amazon MQ in the simulator is a local record of broker configuration and lifecycle. It does not run ActiveMQ or RabbitMQ: no broker endpoint, web console URL or message transport is served, `BrokerInstances` is never returned, and no message is accepted, stored or delivered. Message delivery would need its own demonstrated protocol and is not implemented, so issue #80 is only partly closed.

The service uses the Amazon MQ REST JSON protocol (pinned botocore 1.41.6, API version 2017-11-27) with the IAM prefix `mq`. Each team keeps its own process, SQLite database and token authority, and Regions are isolated.

## Operations

| Area | Operations | Local behaviour |
| --- | --- | --- |
| Configurations | CreateConfiguration, DescribeConfiguration, ListConfigurations, UpdateConfiguration, DescribeConfigurationRevision, ListConfigurationRevisions, DeleteConfiguration | A configuration is `c-` plus 32 hexadecimal digits. Revision 1 is created with the configuration and holds no document, so DescribeConfigurationRevision refuses it. UpdateConfiguration validates and stores revision 2 onward. DeleteConfiguration returns ConflictException while a live broker uses it (current or pending). |
| Brokers | CreateBroker, DescribeBroker, ListBrokers, UpdateBroker, RebootBroker, DeleteBroker | A broker is `b-` plus a UUID, with ARN `arn:aws:mq:<region>:<account>:broker:<name>:<id>`. |
| ActiveMQ users | CreateUser, DescribeUser, ListUsers, UpdateUser, DeleteUser | They apply to ActiveMQ brokers only; a RabbitMQ broker answers BadRequestException. |
| Tags | CreateTags, DeleteTags, ListTags | Brokers and configurations; tags given at creation are stored. |

DescribeBrokerEngineTypes, DescribeBrokerInstanceOptions and Promote answer HTTP 501 `UnknownOperationException`, as does every other operation the pinned model has and this table does not list.

## Decisions taken from the official model

The operations, members, required members, enums and error lists come from the pinned botocore model. The IAM action of every operation is the action of the same name in the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/mq/mq.json); CreateBroker, CreateConfiguration, ListBrokers and ListConfigurations authorize against `*`, broker operations against `arn:aws:mq:<region>:<account>:broker:<name>:<id>` and configuration operations against `arn:aws:mq:<region>:<account>:configuration:<id>`. A denied call returns `ForbiddenException` (HTTP 403), as the operations model it. A broker identifier that does not exist is evaluated against `broker:*:<id>`, so a caller who is denied learns nothing about existence.

From the member documentation: broker names are 1-50 letters, digits, dashes and underscores; configuration names are 1-150 characters of `A-Za-z0-9._~-`; ActiveMQ user names are 2-100 characters of `A-Za-z0-9._~-` and RabbitMQ user names exclude the tilde and `guest`; passwords have at least 12 characters, at least 4 unique characters and no `,`, `:` or `=`; a user has at most 20 groups; list page sizes are 5 to 100 with a default of 20; a broker with SINGLE_INSTANCE takes one subnet, ACTIVE_STANDBY_MULTI_AZ for ActiveMQ takes two, a non-public CLUSTER_MULTI_AZ RabbitMQ broker takes at least one; security groups number 1-125 at creation and 1-5 on update; automatic minor version upgrades must stay enabled from ActiveMQ 5.18 and RabbitMQ 3.13; EFS storage is refused for RabbitMQ; a RabbitMQ broker takes exactly one administrative user. A change refused because the broker is not RUNNING is a ConflictException where the operation models one (UpdateBroker, CreateUser, UpdateUser); RebootBroker, DeleteBroker and DeleteUser model none, so they answer BadRequestException. ACTIVE_STANDBY_MULTI_AZ is accepted for ActiveMQ only and CLUSTER_MULTI_AZ for RabbitMQ only (from the SubnetIds documentation). EngineVersion is not defaulted to the latest version, which the simulator cannot know; when it is omitted, AutoMinorVersionUpgrade false is refused because the default could require the upgrade. AuthenticationStrategy SIMPLE, the documented default, is accepted and has no effect. DataReplicationMode NONE is accepted and stores nothing, so the broker is described as if the member had been omitted; the pinned model documents no default for DataReplicationMode, and CRDR is refused.

## Lifecycle

State is evaluated on every read against the engine clock; no background goroutine writes it. A new, rebooted or deleted broker is `CREATION_IN_PROGRESS`, `REBOOT_IN_PROGRESS` or `DELETION_IN_PROGRESS` for 3 seconds (a simulator choice, not an AWS duration) and then `RUNNING` or gone. Updates, reboots, deletion and user changes require `RUNNING`. A deleted broker keeps its name until the deletion completes; its row and users are purged by the next CreateBroker. `CREATION_FAILED`, `CRITICAL_ACTION_REQUIRED` and `REPLICA` are never reported.

UpdateBroker records EngineVersion, HostInstanceType, SecurityGroups and Configuration as `Pending*` values, which RebootBroker applies when it is accepted (the previous configuration moves to `History`). AutoMinorVersionUpgrade and MaintenanceWindowStartTime apply at once; only the UTC time zone is accepted. A repeated CreateBroker with the same CreatorRequestId and the same parameters returns the existing broker; different parameters return ConflictException. Passwords are not part of that comparison, so no digest of a password is stored: a replay that differs only in a password returns the existing broker and keeps nothing of the new password. ReplicationUser, whose only accepted value false stores nothing, is not compared either. A value that the simulator accepts and then stores and reports exactly as it does an omitted member counts as omitted, so a replay may name it or drop it: AuthenticationStrategy SIMPLE and AutoMinorVersionUpgrade true (the defaults the pinned model documents), a MaintenanceWindowStartTime TimeZone of UTC (the default the pinned model documents and the only zone accepted) or an empty one, a Logs that turns no logging on, an empty Tags map, an empty SubnetIds list (accepted only for a publicly accessible CLUSTER_MULTI_AZ RabbitMQ broker), DataReplicationMode NONE, and a user's ConsoleAccess false and empty Groups. The model documents no default for Logs, SubnetIds, Tags, DataReplicationMode, ConsoleAccess or Groups, and none for an empty TimeZone; these count as omitted because the simulator keeps and reports nothing different for them. Every other member is compared as sent: for example EncryptionOptions with UseAwsOwnedKey true is described only when it was sent, so naming it on a replay of a request that omitted it is a different request, and so is AutoMinorVersionUpgrade false. A broker stored before this rule still returns itself for a replay that repeats its request exactly as sent; for such a broker, naming or dropping one of these values is still a different request. A replay after the broker was deleted creates a new broker.

### Broker engine upgrades

The [Amazon MQ upgrade guide](https://docs.aws.amazon.com/amazon-mq/latest/developer-guide/upgrading-brokers.html) describes version numbers and when upgrades take effect. The simulator accepts a numeric series (`5.18`) or release (`5.17.10`) for a broker. Each component must fit an unsigned 64-bit integer without leading zeroes. It compares the target with the running version, comparing patches only when both specify one. A lower target or malformed version returns `BadRequestException` and leaves any pending change intact. There is no catalog of supported releases or upgrade paths.

Automatic minor upgrades can be disabled only when both the running and pending versions allow it. An omitted or unparseable running version is unknown and requires automatic upgrades. For a broker saved with a malformed version by an earlier release, schedule a valid version with automatic upgrades enabled and reboot. Reboot checks pending versions before applying them.

## Configuration documents

Data is base64 text. For ACTIVEMQ it must be well-formed XML with a single `<broker>` root in the `http://activemq.apache.org/schema/core` namespace; a byte-order mark and whitespace before the root are accepted, text before the root and any DOCTYPE are refused. For RABBITMQ every line must be blank, a `#` comment or `key = value`. The decoded document is at most 32 KiB (simulator choice). Only syntax is checked: nothing is sanitized, `Warnings` is never returned and the document is not applied to any broker.

## Refused input

LdapServerMetadata, LDAP and CONFIG_MANAGED authentication, CloudWatch logging that is turned on, customer managed KMS keys, data replication (DataReplicationMode CRDR, DataReplicationPrimaryBrokerArn, ReplicationUser true) and a time zone other than UTC are refused with BadRequestException before anything is stored. Engine versions, instance types, subnets, security groups and KMS keys are not checked against a catalog or another service; subnets and security groups are stored as given.

## Passwords and users

Passwords are validated and then discarded: they are never stored, returned or logged, and no endpoint exists that could use them. User changes apply at once; UserPendingChanges is never reported. Local caps (simulator choices): 50 brokers and 100 configurations per Region, 100 revisions per configuration, 100 users per broker.

## Upgrade

Configurations stored by the previous release (rows of `aws_catalog_resources` with revision 1 and no revision table rows) load unchanged; their revision 1 stays document-less. Start-up writes no row.

## Console and checks

In **AWS service catalog**, open **Amazon MQ** and select a broker in the current Region. The panel shows the current engine version, pending changes and automatic minor upgrade setting. For a `RUNNING` broker, enter a **Target engine version** or change **Enable automatic minor version upgrades**. Leave the version blank to preserve an existing pending upgrade.

**Save changes** reads the broker again. If the broker state or engine settings have changed, the panel shows the latest values for review and skips the write. Otherwise it sends only changed fields to UpdateBroker. The API has no revision token, so another writer can still change the broker between the read and update.

The automatic upgrade setting takes effect immediately. Choose **Reboot broker** to apply the pending version and any other pending changes. The panel reads DescribeBroker after each action and keeps the broker selected. Choose **Refresh** after the reboot to see the broker return to `RUNNING`. If a write succeeds and the read fails, refresh before trying another change. Selection stays locked while requests run. **Delete broker** asks for confirmation.

Open **Configurations** to list saved configurations, create one or inspect its details. The console uses the same regional APIs as the SDK. Open **Brokers** to return to the broker list. Manage revisions and users through the SDK or Scalar. Concurrent UpdateConfiguration calls on one configuration are serialized. One wins and the others answer ConflictException.

Run `node tools/console/test/mq-brokers.test.mjs` for panel checks. `test/e2e/catalog_fixtures/mq.json` runs in CI through `test/e2e/aws_catalog_fixtures.py`. Run `test/e2e/mq_broker.py` by hand to check a restart during a pending update. The bounded model `formal/MQBrokerLifecycle.tla` checks the lifecycle, refused-write and pending-value rules.
