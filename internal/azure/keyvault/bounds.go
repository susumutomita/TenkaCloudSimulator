package keyvault

// Bounds are the limits of the service in the simulator, for its users.
var Bounds = []string{
	"API versions 2026-04-01, 2025-07-01 and 7.6. Microsoft Entra tokens, roles and access policies are not checked: only the configured local owner may call the vaults. A vault with publicNetworkAccess Disabled or the default network action Deny refuses every request with 403.",
	"Secret values and private keys are stored without encryption in the state file, which the simulator creates with mode 0600. On Windows this mode has no effect. There is no HSM. Use dummy values only.",
	"A vault must exist in the resource catalog. Deleting it, or its resource group, deletes its secrets and keys at once, also with purge protection.",
	"100 secrets and 100 keys in a vault, with the deleted ones, 100 versions of each, 8 MiB in a vault and 32 MiB in all vaults, 25 KB for a secret value, 25 items on a page. One key is made at a time; a request that waits for 10 seconds gets 429.",
	"Software keys only: RSA with 2048, 3072 or 4096 bits, and EC with the curves P-256, P-384 and P-521. HSM keys, symmetric keys, the curve P-256K, exportable keys and key release do not exist.",
	"RotateKey makes a new version on request. Rotation policies, certificates, storage account keys, backup and restore, events and request quotas do not exist.",
}
