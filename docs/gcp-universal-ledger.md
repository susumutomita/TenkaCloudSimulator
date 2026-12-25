# Google Cloud Universal Ledger

Issue #323 covers the [Universal Ledger API v1](https://docs.cloud.google.com/universal-ledger/reference/rest) over one ledger in the simulator's database. The ledger verifies the signature of every transaction, checks its sequence number, and computes roles, balances, issuance limits and settlement. It has no validators and no consensus, it reaches no network of Google, and its tokens have no value.

## Start a ledger

Every account signs with a key of its own, so a ledger begins with one public key: that of the platform operator. Make the key pair yourself, and give the simulator only the public key.

```sh
openssl ecparam -name prime256v1 -genkey -noout -out operator-private.pem
openssl ec -in operator-private.pem -pubout -out operator.pem
tenkacloud-simulator --universal-ledger-operator-key-file operator.pem --state team.sqlite
```

The first start creates the account `platform-operator` with that key. The ledger stays in the database, so later starts do not need the flag. A start with another key is refused. Without a ledger every method returns 403, and the capabilities do not list the service.

The network and its only endpoint are named `local-testing`, in the location `us-central1`.

## Methods

The REST base is `/_simulator/providers/gcp/universalledger/v1`. The project is named by its ID or number.

| Method | Result | Google IAM permission |
| --- | --- | --- |
| `projects.locations.list`, `get` | The location `us-central1` | not documented |
| `projects.locations.endpoints.list`, `get` | The endpoint `local-testing` | `universalledger.endpoints.list`, `get` |
| `endpoints.submitTransaction` | Runs a signed transaction and returns its digest | `universalledger.endpoints.submit` |
| `endpoints.queryData` | An account, now or in an earlier round, or the state of a transaction | `universalledger.endpoints.readNetwork` |
| `endpoints.queryTransactionState` | The state of a transaction | `universalledger.endpoints.readNetwork` |

The permissions are those of the [audit log reference](https://docs.cloud.google.com/universal-ledger/audit-logging). The simulator does not evaluate Google IAM: the owner of the configured project may call all methods, and everyone else gets 403. What an account may do on the ledger is decided by its key.

Transactions and queries are serialized [protocol buffer messages](https://github.com/googleapis/googleapis/tree/master/google/cloud/universalledger/v1) in Base64 inside the JSON request, as in Google Cloud. The Python client `google-cloud-universalledger` works with its REST transport and the simulator's endpoint. There is no gRPC port. The console has no page, because a browser form cannot sign such a message.

## Transactions

| Sender | Transactions |
| --- | --- |
| Platform operator | `createCurrencyOperator`, `transferCurrencyOperator`, `transferPlatformOperator` |
| Currency operator | `createClearinghouse`, `createTokenManager`, `createAccountManager` |
| Clearinghouse | `increaseTokenIssuanceLimit`, `decreaseTokenIssuanceLimit`, `settlementRequest` |
| Token manager | `mint`, `burn` |
| Account manager | `createAccount`, `activateAccount`, `deactivateAccount`, `addRoles`, `removeRoles`, `changeAccountManager` |
| User account | `transfer` |
| Any account | `replaceSigningPublicKey`, `removeSigningPublicKey`, and a chain of the transactions above |

A transaction with a wrong signature, sequence number, network or field is refused with 400 and leaves nothing behind. An accepted transaction runs once, in a round of its own, and is final when the method returns. If it breaks a rule of the ledger, the submit method still returns its digest, the certificate holds the error, and only the sequence number of the sender goes up. The same bytes sent again return the same digest and do not run again.

A chain runs all its units or none. All accounts that sign a unit must also sign the chain. If a unit replaces or removes a key, the units after it need a signature that is valid without that key.

## Choices of the simulator

Google does not document these points:

- Account IDs are derived from the digest of the creating transaction. The certificate returns the ID in a `transaction_output` event with the attribute `account_id`.
- A user has one token manager. `mint` and `burn` need a user of the sending token manager.
- A transfer between users of two token managers makes the first one owe the second one the amount. With `SETTLEMENT_MODE_DEFERRED` the clearinghouse tracks the net debt until a `settlementRequest`. With `SETTLEMENT_MODE_INSTANT` it is settled in the transfer. A settlement moves the issued tokens and the same part of the issuance limit, because the limit stands for the reserve funds.
- Tokens that another token manager still owes cannot be burned before the settlement.
- Balances, limits and debts are for the account itself and its currency operator, with a signed query. The account manager and the token manager of a user read them too, and the clearinghouse reads those of token managers. Everyone else gets the account without them and their paths in `redactedFields`. Those who hold these positions now count, also for an earlier round, so a replaced operator reads nothing.
- A settlement needs as many issued tokens at the token manager that owes. If debts go round in a circle and all tokens are burned, one of them mints the amount again, the clearinghouse settles the debts in order, and the tokens are burned.
- An inactive user can still receive tokens.

## Not served

These requests return 501 `UNIMPLEMENTED` with the reason:

- contracts: `createContract`, `invokeContractMethod`, `grantContractPermissions` and the contract token manager
- keys of the formats ML-DSA-44 and ML-DSA-65, which the Go standard library cannot verify, and the deprecated Tink format
- `submitOperationalTransaction`, which makes network snapshots
- the deprecated `queryAccount`, which cannot say which fields it leaves out

A certificate has no validator signatures, state checksums or Merkle path, because there are no validators to make them.

## Limits

A ledger holds at most 1,000 accounts and 5,000 transactions, and 10 token managers for each currency operator. A full ledger can still be read, but takes no transaction; a new one needs a new database (`--state`). A chain has at most 10 units, and a request at most 64 KiB. A key is one PEM block of at most 1 KiB without other text. IDs have at most 60 and comments at most 128 characters, as in Google Cloud.
