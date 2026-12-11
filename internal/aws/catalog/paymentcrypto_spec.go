package catalog

var paymentCryptography = &Service{
	Model: pcModel, Title: "AWS Payment Cryptography", IAMPrefix: "payment-cryptography", Issues: []int{264},
	Ops: []Op{
		{Name: "CreateKey", Kind: Native, Handle: pcCreateKey},
		{Name: "GetKey", Kind: Native, Handle: pcGetKey},
		{Name: "ListKeys", Kind: Native, Handle: pcListKeys},
		{Name: "DeleteKey", Kind: Native, Handle: pcDeleteKey},
		{Name: "RestoreKey", Kind: Native, Handle: pcRestoreKey},
		{Name: "StartKeyUsage", Kind: Native, Handle: pcStartKeyUsage},
		{Name: "StopKeyUsage", Kind: Native, Handle: pcStopKeyUsage},
		{Name: "CreateAlias", Kind: Native, Handle: pcCreateAlias},
		{Name: "GetAlias", Kind: Native, Handle: pcGetAlias},
		{Name: "ListAliases", Kind: Native, Handle: pcListAliases},
		{Name: "UpdateAlias", Kind: Native, Handle: pcUpdateAlias},
		{Name: "DeleteAlias", Kind: Native, Handle: pcDeleteAlias},
		{Name: "TagResource", Kind: Native, Handle: pcTagResource},
		{Name: "UntagResource", Kind: Native, Handle: pcUntagResource},
		{Name: "ListTagsForResource", Kind: Native, Handle: pcListTags},
	},
	Bounds: []string{
		"No hardware security module and no PCI property is simulated: CreateKey draws key material from the operating system's random source and keeps it unwrapped in the simulator's SQLite database, so nothing here is PCI PIN, PCI P2PE or FIPS 140 evidence. No operation returns key material.",
		"CreateKey generates symmetric keys only, with the key usages, key algorithms and combinations of key modes of use that the section \"Symmetric Keys\" of the user guide page \"Understanding key attributes for AWS Payment Cryptography key\" lists, plus the four HMAC algorithms for TR31_M7_HMAC_KEY that the pages \"Creating keys\" and \"Key types for specific data operations\" use. Every other combination, KeyClass ASYMMETRIC_KEY_PAIR, PRIVATE_KEY and PUBLIC_KEY (RSA and ECC keys), TR31_P1_PIN_GENERATION_KEY, DeriveKeyUsage and a non-empty ReplicationRegions return ValidationException and store nothing.",
		"KeyCheckValue is computed as the CreateKey reference defines it: ANSI_X9_24 for TDES keys, CMAC for AES keys and HMAC for HMAC keys. A KeyCheckValueAlgorithm other than that one for the key's algorithm returns ValidationException. AWS does not publish the length of a generated HMAC key; the simulator uses the output length of the key's hash.",
		"Key state is derived from the engine clock on every read, with no background work: DeleteKey disables the key and schedules deletion after DeleteKeyInDays (3 to 180, default 7; the up to 24 further hours AWS may take are not simulated), RestoreKey cancels it and leaves the key disabled, and at the deadline the key is DELETE_COMPLETE. GetKey and ListKeys report a deleted key for 30 more days, a retention the simulator chooses because AWS does not publish one; after it the key returns ResourceNotFoundException. The stored key material and tags of a deleted key are erased by the next CreateKey in that Region.",
		"AWS does not document the error of a lifecycle call in the wrong state; the simulator returns ConflictException for DeleteKey on a key that is pending deletion, RestoreKey on a key that is not, StartKeyUsage and StopKeyUsage on a key that is pending deletion, and TagResource or UntagResource on a key that is pending deletion (which the user guide excludes), and ResourceNotFoundException for all of them on a deleted key. StartKeyUsage on an enabled key and StopKeyUsage on a disabled key succeed and change nothing. An enabled key reports UsageStartTimestamp and a disabled key UsageStopTimestamp, as the user guide examples show.",
		"Aliases are separate resources: CreateAlias and UpdateAlias accept a KeyArn of a key in the same Region that is not deleted (otherwise ResourceNotFoundException), UpdateAlias without KeyArn removes the association, and an alias whose key has been deleted is reported without KeyArn, as \"About aliases\" states (\"Deleting keys\" says the aliases are deleted instead; the simulator follows the former). A second alias of the same name returns ConflictException. KeyIdentifier accepts a key ARN, an alias name or an alias ARN.",
		"The quotas of the page \"AWS Payment Cryptography endpoints and quotas\" apply in each Region: 2,000 keys, not counting deleted keys, and 2,000 aliases; one more returns ServiceQuotaExceededException. A key holds at most 50 tags (\"About tags in AWS Payment Cryptography\"); a tag key that begins with aws: or a control character in a tag key or value returns ValidationException; the request rate quotas are not simulated. ListKeys, ListAliases and ListTagsForResource return 50 items by default and at most MaxResults (1 to 100), with a NextToken bound to the operation, the Region and the filter.",
		"Authorization follows the service authorization reference: CreateKey, ListKeys and ListAliases on *, CreateKey with Tags also needs payment-cryptography:TagResource on the new key ARN, key operations and tag operations on the key ARN, alias operations on the alias ARN and, when the request carries KeyArn, on that key ARN as well. A KeyIdentifier that is an alias resolving to no key is authorized on every key of the Region before it is reported missing. Condition keys (payment-cryptography:RequestAlias, ResourceAliases, KeyAlgorithm and the tag keys) and resource-based policies are not evaluated. AccessDeniedException uses HTTP 400, as the API reference lists it.",
		"ImportKey, ExportKey, GetParametersForImport, GetParametersForExport, GetPublicKeyCertificate, GetCertificateSigningRequest, AddKeyReplicationRegions, RemoveKeyReplicationRegions, EnableDefaultKeyReplicationRegions, DisableDefaultKeyReplicationRegions and GetDefaultKeyReplicationRegions return UnknownOperationException with HTTP 501: they need TR-31 or TR-34 key blocks, certificate chains of the service's certificate authority or other Regions' key stores. The data plane is the separate service AWS Payment Cryptography Data.",
	},
}

var paymentCryptographyData = &Service{
	Model: pcDataModel, Title: "AWS Payment Cryptography Data", IAMPrefix: "payment-cryptography", Issues: []int{264},
	Ops: []Op{
		{Name: "EncryptData", Kind: Native, Handle: pcEncryptData},
		{Name: "DecryptData", Kind: Native, Handle: pcDecryptData},
		{Name: "GenerateMac", Kind: Native, Handle: pcGenerateMac},
		{Name: "VerifyMac", Kind: Native, Handle: pcVerifyMac},
		{Name: "GenerateCardValidationData", Kind: Native, Handle: pcGenerateCardValidationData},
		{Name: "VerifyCardValidationData", Kind: Native, Handle: pcVerifyCardValidationData},
	},
	Bounds: []string{
		"The operations compute real results with the keys that the AWS Payment Cryptography control plane of this simulator created, using published algorithms that have known-answer tests: TDES and AES in ECB and CBC mode (NIST SP 800-38A), CMAC (NIST SP 800-38B, RFC 4493), HMAC with SHA-224, SHA-256, SHA-384 and SHA-512 (RFC 4231) and the card verification value. No hardware security module is involved and no result is PCI evidence. The simulator stores and logs no request or response data.",
		"EncryptData and DecryptData serve the Symmetric member with Mode ECB or CBC and a TR31_D0_SYMMETRIC_DATA_ENCRYPTION_KEY (TDES_2KEY, TDES_3KEY, AES_128, AES_192, AES_256). The data must be whole blocks (8 bytes for TDES, 16 for AES), as the user guide requires the caller to pad; InitializationVector is one block and defaults to zero. The modes CFB, CFB1, CFB8, CFB64, CFB128 and OFB, the members Asymmetric, Dukpt and Emv, WrappedKey, PaddingType and an InitializationVector in ECB mode return ValidationException.",
		"GenerateMac and VerifyMac serve Algorithm HMAC with a TR31_M7_HMAC_KEY whose algorithm is HMAC_SHA224, HMAC_SHA256, HMAC_SHA384 or HMAC_SHA512, and Algorithm CMAC with a TR31_M6_ISO_9797_5_CMAC_KEY (TDES or AES). An HMAC is the whole hash output and MacLength has no effect on it, as \"Generate MAC\" states; a CMAC is the whole block or its leftmost MacLength hexadecimal characters, 8 or 16. VerifyMac compares the Mac with the value GenerateMac returns for the same MacLength. The algorithms ISO9797_ALGORITHM1, ISO9797_ALGORITHM3, HMAC_SHA224 to HMAC_SHA512 (for TDES or AES keys) and the members EmvMac, DukptCmac, DukptIso9797Algorithm1 and DukptIso9797Algorithm3 return ValidationException.",
		"GenerateCardValidationData and VerifyCardValidationData serve CardVerificationValue1 and CardVerificationValue2 (computed with service code 000) with a TDES_2KEY TR31_C0_CARD_VERIFICATION_KEY; ValidationDataLength is 3 to 5 and defaults to 3, and verification compares as many digits as ValidationData holds. The members AmexCardSecurityCodeVersion1, AmexCardSecurityCodeVersion2, CardHolderVerificationValue, DynamicCardVerificationCode, DynamicCardVerificationValue and DiscoverDynamicCardVerificationCode return ValidationException.",
		"Each operation accepts only the key usage, key algorithms and combinations of key modes of use that the user guide page \"Key types for specific data operations\" lists for it; as on that page, a MAC key with NoRestrictions is not accepted and VerifyCardValidationData needs Generate. A key that is disabled or pending deletion returns ValidationException, an error code the simulator chooses because AWS documents only that such a key cannot be used; a deleted or unknown key returns ResourceNotFoundException with HTTP 404. A failed verification returns VerificationFailedException with HTTP 400 and the Reason INVALID_MAC or INVALID_VALIDATION_DATA.",
		"Authorization uses the IAM prefix payment-cryptography, as the service authorization reference lists the data plane actions: the operation must be allowed on the key ARN and, when KeyIdentifier is an alias, on the alias ARN as well. AccessDeniedException uses HTTP 403. Condition keys and resource-based policies are not evaluated, and the request rate quotas are not simulated.",
		"ReEncryptData, TranslateKeyMaterial, GeneratePinData, TranslatePinData, VerifyPinData, GenerateMacEmvPinChange and VerifyAuthRequestCryptogram return UnknownOperationException with HTTP 501: PIN blocks, DUKPT and EMV key derivation and key translation are not implemented.",
	},
}
