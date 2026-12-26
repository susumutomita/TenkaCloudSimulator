# Local ports

Some services speak a protocol that does not travel over HTTP. Each resource of such a service gets a TCP port of its own on `127.0.0.1`, which clients use with the libraries they use with AWS.

| Service | Resource | Protocol |
| --- | --- | --- |
| [Amazon DocumentDB](aws-documentdb.md#mongodb-clients) | cluster with the engine docdb that has an instance and is not stopped | MongoDB (OP_MSG) |
| [Amazon ElastiCache](aws-elasticache.md#redis-clients) | cache cluster or replication group with the engine redis or valkey | Redis (RESP2 and RESP3) |
| [Amazon MemoryDB](aws-memorydb.md#redis-clients) | cluster | Redis (RESP2 and RESP3) |
| [Amazon Keyspaces](aws-keyspaces.md#cql-clients) | a Region with a keyspace | CQL native protocol (versions 3 and 4) |
| [Amazon FSx](aws-fsx.md#nfs-clients) | OpenZFS file system | NFS version 3, with MOUNT on the same port |
| [AWS Storage Gateway](aws-storagegateway.md#nfs-clients) | NFS file share of a running S3 File Gateway | NFS version 3, with MOUNT on the same port |
| [AWS Transfer Family](aws-transfer-family.md#sftp-clients) | SFTP server with service-managed users and Amazon S3 | SFTP version 3 |

## Which ports are open

- A port listens on `127.0.0.1` only. No option changes the address, so other computers cannot connect.
- Ports open only in a standalone simulator that uses authentication. With `--allow-remote` or `--unsafe-no-auth`, and in a Battle, none opens, and no endpoint is shown.
- A port opens within a second after its resource is created and closes within a second after its deletion. The service's own Describe operation returns the address and the port once the resource is available. Amazon Keyspaces has no such operation; look for its ports in the list below.
- The operating system chooses the number. The resource keeps it over a restart, unless another program took it meanwhile.
- `GET /_simulator/v1/local-ports` lists the open ports of the resources that the caller may connect to. It is not an AWS API. A service that signs in users of its own, such as MemoryDB, asks for the permission on the user at sign-in.

## Sign in

Except for [NFS](#nfs), no port has a password of its own, and none is stored. A client signs in with a credential of this simulator, in the way its protocol allows:

| User name | Password |
| --- | --- |
| any name except one that starts with `TCSIM` | an access token of the simulator, the one that signs in to the console |
| an access key ID (`TCSIM…`) | its secret access key |

MongoDB clients of Amazon DocumentDB prove the password without sending it (SCRAM), so they sign in with an access key only.

A service that signs users in with IAM takes its signed token instead. The identity also needs the IAM action that the service names. The simulator checks the credential and the action again for each command, so after a session is revoked or a policy changed, the next command of an open connection is refused and ends it. A CQL statement that a policy does not allow is refused alone; the connection stays.

Users of AWS Transfer Family sign in with the private key of an imported SSH public key, never with a password.

### NFS

NFS has no sign-in, so the rules above do not hold for it. The random part of a path admits a client instead: the `Path` of a Storage Gateway file share, which DescribeNFSFileShares returns, or the `VolumePath` of an FSx for OpenZFS volume, which DescribeVolumes returns. The simulator makes it with the share or file system and stores it, and it stays valid until that is deleted, also after the credential or the permission that read it ended. For each operation the simulator checks what the role of the share or the exports of the volume allow, not who the client is. See who can connect to a [file share](aws-storagegateway.md#who-can-connect) and to a [file system](aws-fsx.md#who-can-connect).

## TLS

A resource with encryption in transit has a TLS port. Its certificate is valid for `127.0.0.1` and `localhost` and is signed by an authority that the simulator makes at each start. The authority can sign for no other name, and its key never leaves the process. Give the client the authority's certificate:

```bash
curl -H "X-Simulator-Token: $TOKEN" -o local-ports-ca.pem http://127.0.0.1:4566/_simulator/v1/local-ports/ca.pem
```

## Limits

These are limits of the simulator: 64 open ports, 200 connections, 50 of them not signed in, 10 seconds to sign in and one hour without a message, or five minutes while the simulator keeps more than 64 KB for the connection (described below). A resource beyond the 64th has no endpoint until another port closes.

All ports share one database with the rest of the simulator. A command gets it for about 2 seconds: after that the simulator ends it at its next step, undoes it and refuses it. The ports take turns, so many busy clients of one port delay those of another by a few commands only, and after a command that took long, other requests have the database for as long. Queued commands, the schema that a CQL statement uses, open files, SFTP sessions and replies that clients have not read yet take at most 128 MB for all connections together, not counting the first 64 KB of each.
