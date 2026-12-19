package catalog

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func pcSymmetric(mode string, iv ...string) map[string]any {
	attributes := map[string]any{"Mode": mode}
	if len(iv) == 1 {
		attributes["InitializationVector"] = iv[0]
	}
	return map[string]any{"Symmetric": attributes}
}

// EncryptData and DecryptData through the API reproduce the NIST examples
// when the key holds the example key.
func TestPaymentCryptographyEncryptDataMatchesPublishedVectors(t *testing.T) {
	l := newPCLab(t)
	modes := []string{"Encrypt", "Decrypt", "Wrap", "Unwrap"}
	const usage = "TR31_D0_SYMMETRIC_DATA_ENCRYPTION_KEY"
	aes := l.key(usage, "AES_128", modes...)
	l.material(aes, "2b7e151628aed2a6abf7158809cf4f3c")
	aes256 := l.key(usage, "AES_256", modes...)
	l.material(aes256, "603deb1015ca71be2b73aef0857d77811f352c073b6108d72d9810a30914dff4")
	tdes := l.key(usage, "TDES_3KEY", modes...)
	l.material(tdes, "0123456789abcdef23456789abcdef01456789abcdef0123")
	plain := "6BC1BEE22E409F96E93D7E117393172AAE2D8A571E03AC9C9EB76FAC45AF8E51"
	for _, c := range []struct {
		name, key      string
		attributes     map[string]any
		plain, cipher  string
		checkValueSize int
	}{
		{"AES-128 ECB", aes, pcSymmetric("ECB"), plain, "3AD77BB40D7A3660A89ECAF32466EF97F5D3D58503B9699DE785895A96FDBAAF", 6},
		{"AES-256 ECB", aes256, pcSymmetric("ECB"), plain, "F3EED1BDB5D2A03C064B5A7E3DB181F8591CCB10D410ED26DC5BA74A31362870", 6},
		{"AES-128 CBC", aes, pcSymmetric("CBC", "000102030405060708090A0B0C0D0E0F"), plain, "7649ABAC8119B246CEE98E9B12E9197D5086CB9B507219EE95DB113A917678B2", 6},
		{"TDES ECB", tdes, pcSymmetric("ECB"), "54686520717566636B2062726F776E20666F78206A756D70", "A826FD8CE53B855FCCE21C8112256FE668D5C05DD9B6B900", 6},
	} {
		encrypted := l.dp(pcKeyPath(c.key, "encrypt"), map[string]any{"PlainText": strings.ToLower(c.plain), "EncryptionAttributes": c.attributes})
		expect(t, encrypted, 200, "")
		if len(encrypted.body) != 3 || encrypted.body["CipherText"] != c.cipher || encrypted.body["KeyArn"] != c.key || len(str(encrypted.body["KeyCheckValue"])) != c.checkValueSize {
			t.Errorf("%s: %s", c.name, encrypted.raw)
		}
		decrypted := l.dp(pcKeyPath(c.key, "decrypt"), map[string]any{"CipherText": c.cipher, "DecryptionAttributes": c.attributes})
		expect(t, decrypted, 200, "")
		if len(decrypted.body) != 3 || decrypted.body["PlainText"] != c.plain || decrypted.body["KeyArn"] != c.key || decrypted.body["KeyCheckValue"] != l.getKey(c.key)["KeyCheckValue"] {
			t.Errorf("%s: %s", c.name, decrypted.raw)
		}
	}
	// Without InitializationVector CBC starts from zero.
	zero := l.dp(pcKeyPath(aes, "encrypt"), map[string]any{"PlainText": plain, "EncryptionAttributes": pcSymmetric("CBC")})
	explicit := l.dp(pcKeyPath(aes, "encrypt"), map[string]any{"PlainText": plain, "EncryptionAttributes": pcSymmetric("CBC", strings.Repeat("0", 32))})
	other := l.dp(pcKeyPath(aes, "encrypt"), map[string]any{"PlainText": plain, "EncryptionAttributes": pcSymmetric("CBC", strings.Repeat("0", 31)+"1")})
	if zero.status != 200 || zero.body["CipherText"] != explicit.body["CipherText"] || zero.body["CipherText"] == other.body["CipherText"] {
		t.Fatal(zero.raw, explicit.raw, other.raw)
	}
	// The path label is also accepted fully percent-encoded, as SDKs send it.
	escaped := strings.NewReplacer(":", "%3A", "/", "%2F").Replace(aes)
	if r := l.dp("/keys/"+escaped+"/encrypt", map[string]any{"PlainText": plain, "EncryptionAttributes": pcSymmetric("ECB")}); r.status != 200 || r.body["KeyArn"] != aes {
		t.Fatal(r.raw)
	}
}

func TestPaymentCryptographyEncryptDataRefusals(t *testing.T) {
	l := newPCLab(t)
	const usage = "TR31_D0_SYMMETRIC_DATA_ENCRYPTION_KEY"
	both := l.key(usage, "AES_128", "Encrypt", "Decrypt", "Wrap", "Unwrap")
	encryptOnly := l.key(usage, "AES_128", "Encrypt", "Wrap")
	decryptOnly := l.key(usage, "AES_128", "Decrypt", "Unwrap")
	unrestricted := l.key(usage, "TDES_2KEY", "NoRestrictions")
	kek := l.key("TR31_K0_KEY_ENCRYPTION_KEY", "AES_128", "Encrypt", "Decrypt", "Wrap", "Unwrap")
	block := strings.Repeat("00", 16)
	encrypt := func(key string, input map[string]any) reply { return l.dp(pcKeyPath(key, "encrypt"), input) }
	decrypt := func(key string, input map[string]any) reply { return l.dp(pcKeyPath(key, "decrypt"), input) }
	plain := func(attributes map[string]any) map[string]any {
		return map[string]any{"PlainText": block, "EncryptionAttributes": attributes}
	}
	for name, r := range map[string]reply{
		"CFB mode":                    encrypt(both, plain(pcSymmetric("CFB"))),
		"CFB1 mode":                   encrypt(both, plain(pcSymmetric("CFB1"))),
		"CFB8 mode":                   encrypt(both, plain(pcSymmetric("CFB8"))),
		"CFB64 mode":                  encrypt(both, plain(pcSymmetric("CFB64"))),
		"CFB128 mode":                 encrypt(both, plain(pcSymmetric("CFB128"))),
		"OFB mode":                    encrypt(both, plain(pcSymmetric("OFB"))),
		"unknown mode":                encrypt(both, plain(pcSymmetric("GCM"))),
		"no mode":                     encrypt(both, plain(map[string]any{"Symmetric": map[string]any{}})),
		"asymmetric attributes":       encrypt(both, plain(map[string]any{"Asymmetric": map[string]any{"PaddingType": "OAEP_SHA256"}})),
		"DUKPT attributes":            encrypt(both, plain(map[string]any{"Dukpt": map[string]any{"KeySerialNumber": "FFFF9876543210E00001"}})),
		"EMV attributes":              encrypt(both, plain(map[string]any{"Emv": map[string]any{"MajorKeyDerivationMode": "EMV_OPTION_A", "PrimaryAccountNumber": "1000000000000432", "PanSequenceNumber": "27", "SessionDerivationData": "02BB000000000000"}})),
		"empty attributes":            encrypt(both, plain(map[string]any{})),
		"padding type":                encrypt(both, plain(map[string]any{"Symmetric": map[string]any{"Mode": "ECB", "PaddingType": "PKCS1"}})),
		"vector in ECB mode":          encrypt(both, plain(pcSymmetric("ECB", strings.Repeat("0", 32)))),
		"TDES-sized vector for AES":   encrypt(both, plain(pcSymmetric("CBC", strings.Repeat("0", 16)))),
		"AES-sized vector for TDES":   encrypt(unrestricted, plain(pcSymmetric("CBC", strings.Repeat("0", 32)))),
		"vector of another length":    encrypt(both, plain(pcSymmetric("CBC", strings.Repeat("0", 24)))),
		"partial AES block":           encrypt(both, map[string]any{"PlainText": strings.Repeat("00", 8), "EncryptionAttributes": pcSymmetric("ECB")}),
		"partial TDES block":          encrypt(unrestricted, map[string]any{"PlainText": strings.Repeat("00", 12), "EncryptionAttributes": pcSymmetric("ECB")}),
		"odd hexadecimal":             encrypt(both, map[string]any{"PlainText": "000", "EncryptionAttributes": pcSymmetric("ECB")}),
		"not hexadecimal":             encrypt(both, map[string]any{"PlainText": "zz", "EncryptionAttributes": pcSymmetric("ECB")}),
		"wrapped key":                 encrypt(both, map[string]any{"PlainText": block, "EncryptionAttributes": pcSymmetric("ECB"), "WrappedKey": map[string]any{"WrappedKeyMaterial": map[string]any{"Tr31KeyBlock": strings.Repeat("A", 56)}}}),
		"missing plaintext":           encrypt(both, map[string]any{"EncryptionAttributes": pcSymmetric("ECB")}),
		"decrypt-only key encrypts":   encrypt(decryptOnly, plain(pcSymmetric("ECB"))),
		"key encryption key encrypts": encrypt(kek, plain(pcSymmetric("ECB"))),
		"encrypt-only key decrypts":   decrypt(encryptOnly, map[string]any{"CipherText": block, "DecryptionAttributes": pcSymmetric("ECB")}),
		"partial cipher block":        decrypt(both, map[string]any{"CipherText": strings.Repeat("00", 15), "DecryptionAttributes": pcSymmetric("ECB")}),
		"decrypt with wrapped key":    decrypt(both, map[string]any{"CipherText": block, "DecryptionAttributes": pcSymmetric("ECB"), "WrappedKey": map[string]any{"WrappedKeyMaterial": map[string]any{"Tr31KeyBlock": strings.Repeat("A", 56)}}}),
	} {
		expectNamed(t, name, r, 400, "ValidationException")
	}
	// Each documented combination of modes does what it permits.
	for name, r := range map[string]reply{
		"encrypt-only key encrypts": encrypt(encryptOnly, plain(pcSymmetric("ECB"))),
		"unrestricted key encrypts": encrypt(unrestricted, map[string]any{"PlainText": strings.Repeat("00", 8), "EncryptionAttributes": pcSymmetric("CBC", strings.Repeat("0", 16))}),
		"decrypt-only key decrypts": decrypt(decryptOnly, map[string]any{"CipherText": block, "DecryptionAttributes": pcSymmetric("ECB")}),
		"unrestricted key decrypts": decrypt(unrestricted, map[string]any{"CipherText": strings.Repeat("00", 8), "DecryptionAttributes": pcSymmetric("ECB")}),
	} {
		expectNamed(t, name, r, 200, "")
	}
}

// A key that is disabled, pending deletion or deleted performs no
// cryptographic operation; enabling or restoring it makes it usable again.
func TestPaymentCryptographyDataOperationsNeedAUsableKey(t *testing.T) {
	l := newPCLab(t)
	key := l.dataKey()
	expect(t, l.cp("CreateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": key}), 200, "")
	encrypt := func(identifier string) reply {
		return l.dp(pcKeyPath(identifier, "encrypt"), map[string]any{"PlainText": strings.Repeat("00", 16), "EncryptionAttributes": pcSymmetric("ECB")})
	}
	expect(t, encrypt(key), 200, "")
	expect(t, l.cp("StopKeyUsage", map[string]any{"KeyIdentifier": key}), 200, "")
	expect(t, encrypt(key), 400, "ValidationException")
	expect(t, encrypt("alias/app"), 400, "ValidationException")
	expect(t, l.cp("StartKeyUsage", map[string]any{"KeyIdentifier": key}), 200, "")
	expect(t, encrypt("alias/app"), 200, "")
	expect(t, l.cp("DeleteKey", map[string]any{"KeyIdentifier": key, "DeleteKeyInDays": 3}), 200, "")
	if r := encrypt(key); r.status != 400 || r.code() != "ValidationException" || !strings.Contains(r.raw, "pending deletion") {
		t.Fatal(r.raw)
	}
	// Restored but still disabled.
	expect(t, l.cp("RestoreKey", map[string]any{"KeyIdentifier": key}), 200, "")
	expect(t, encrypt(key), 400, "ValidationException")
	expect(t, l.cp("StartKeyUsage", map[string]any{"KeyIdentifier": key}), 200, "")
	expect(t, encrypt(key), 200, "")
	expect(t, l.cp("DeleteKey", map[string]any{"KeyIdentifier": key, "DeleteKeyInDays": 3}), 200, "")
	l.now = l.now.Add(3*24*time.Hour - time.Millisecond)
	expect(t, encrypt(key), 400, "ValidationException")
	l.now = l.now.Add(time.Millisecond)
	for _, identifier := range []string{key, "alias/app", "alias/none", "arn:aws:payment-cryptography:us-east-1:000000000000:key/abcdefghijklmnop"} {
		r := encrypt(identifier)
		expectNamed(t, identifier, r, 404, "ResourceNotFoundException")
		if r.body["ResourceId"] != identifier {
			t.Errorf("%s: %s", identifier, r.raw)
		}
	}
}

func pcMacInput(key, message string, algorithm any, extra ...any) map[string]any {
	input := map[string]any{"KeyIdentifier": key, "MessageData": message, "GenerationAttributes": map[string]any{"Algorithm": algorithm}}
	for i := 0; i+1 < len(extra); i += 2 {
		input[extra[i].(string)] = extra[i+1]
	}
	return input
}

func pcVerifyInput(key, message, mac string, algorithm any, extra ...any) map[string]any {
	input := pcMacInput(key, message, algorithm, extra...)
	input["VerificationAttributes"] = input["GenerationAttributes"]
	delete(input, "GenerationAttributes")
	input["Mac"] = mac
	return input
}

// GenerateMac through the API reproduces RFC 4493, NIST SP 800-38B and, for
// HMAC with a key of the simulator's length, an independent computation.
func TestPaymentCryptographyMacMatchesPublishedVectors(t *testing.T) {
	l := newPCLab(t)
	aes := l.key("TR31_M6_ISO_9797_5_CMAC_KEY", "AES_128", "Generate", "Verify")
	l.material(aes, "2b7e151628aed2a6abf7158809cf4f3c")
	tdes := l.key("TR31_M6_ISO_9797_5_CMAC_KEY", "TDES_2KEY", "Generate", "Verify")
	l.material(tdes, "4cf15134a2850dd58a3d10ba80570d38")
	message := "6bc1bee22e409f96e93d7e117393172aae2d8a571e03ac9c9eb76fac45af8e5130c81c46a35ce411"
	for _, c := range []struct {
		name string
		in   map[string]any
		mac  string
	}{
		{"AES CMAC", pcMacInput(aes, message, "CMAC"), "DFA66747DE9AE63030CA32611497C827"},
		{"AES CMAC of 16 characters", pcMacInput(aes, message, "CMAC", "MacLength", 16), "DFA66747DE9AE630"},
		{"AES CMAC of 8 characters", pcMacInput(aes, message, "CMAC", "MacLength", 8), "DFA66747"},
		{"TDES CMAC", pcMacInput(tdes, message[:40], "CMAC"), "62DD1B471902BD4E"},
		{"TDES CMAC of 16 characters", pcMacInput(tdes, message[:40], "CMAC", "MacLength", 16), "62DD1B471902BD4E"},
		{"TDES CMAC of 8 characters", pcMacInput(tdes, message[:40], "CMAC", "MacLength", 8), "62DD1B47"},
	} {
		generated := l.dp("/mac/generate", c.in)
		expect(t, generated, 200, "")
		key := str(c.in["KeyIdentifier"])
		if len(generated.body) != 3 || generated.body["Mac"] != c.mac || generated.body["KeyArn"] != key || generated.body["KeyCheckValue"] != l.getKey(key)["KeyCheckValue"] {
			t.Errorf("%s: %s", c.name, generated.raw)
		}
		verify := pcVerifyInput(key, str(c.in["MessageData"]), strings.ToLower(c.mac), "CMAC")
		if length, sent := c.in["MacLength"]; sent {
			verify["MacLength"] = length
		}
		verified := l.dp("/mac/verify", verify)
		expect(t, verified, 200, "")
		if len(verified.body) != 2 || verified.body["KeyArn"] != key || verified.body["KeyCheckValue"] != generated.body["KeyCheckValue"] {
			t.Errorf("%s: %s", c.name, verified.raw)
		}
	}
	for algorithm, size := range map[string]int{"HMAC_SHA224": 28, "HMAC_SHA256": 32, "HMAC_SHA384": 48, "HMAC_SHA512": 64} {
		key := l.key("TR31_M7_HMAC_KEY", algorithm, "Generate", "Verify")
		material := strings.Repeat("0b", size)
		l.material(key, material)
		want := pcUpperHex(pcHMACSum(pcHash(algorithm), pcHex(t, material), []byte("Hi There")))
		// MacLength has no effect on an HMAC.
		for _, input := range []map[string]any{pcMacInput(key, "4869205468657265", "HMAC"), pcMacInput(key, "4869205468657265", "HMAC", "MacLength", 8)} {
			generated := l.dp("/mac/generate", input)
			expect(t, generated, 200, "")
			if generated.body["Mac"] != want || len(want) != size*2 {
				t.Errorf("%s: %s", algorithm, generated.raw)
			}
		}
		expectNamed(t, algorithm, l.dp("/mac/verify", pcVerifyInput(key, "4869205468657265", want, "HMAC")), 200, "")
	}
}

func TestPaymentCryptographyMacRefusalsAndFailedVerification(t *testing.T) {
	l := newPCLab(t)
	cmac := l.key("TR31_M6_ISO_9797_5_CMAC_KEY", "AES_128", "Generate", "Verify")
	tdes := l.key("TR31_M6_ISO_9797_5_CMAC_KEY", "TDES_3KEY", "Generate", "Verify")
	hmacKey := l.key("TR31_M7_HMAC_KEY", "HMAC_SHA256", "Generate", "Verify")
	generateOnly := l.key("TR31_M6_ISO_9797_5_CMAC_KEY", "AES_128", "Generate")
	verifyOnly := l.key("TR31_M6_ISO_9797_5_CMAC_KEY", "AES_128", "Verify")
	unrestricted := l.key("TR31_M6_ISO_9797_5_CMAC_KEY", "AES_128", "NoRestrictions")
	blockHMAC := l.key("TR31_M7_HMAC_KEY", "AES_128", "Generate", "Verify")
	retail := l.key("TR31_M3_ISO_9797_3_MAC_KEY", "TDES_2KEY", "Generate", "Verify")
	good := l.dp("/mac/generate", pcMacInput(cmac, "00", "CMAC"))
	expect(t, good, 200, "")
	mac := str(good.body["Mac"])
	dukpt := map[string]any{"KeySerialNumber": "932A6E954ABB32DD00000001", "DukptKeyVariant": "BIDIRECTIONAL"}
	union := func(member string, value any) map[string]any {
		return map[string]any{"KeyIdentifier": cmac, "MessageData": "00", "GenerationAttributes": map[string]any{member: value}}
	}
	for name, r := range map[string]reply{
		"ISO 9797 algorithm 1":       l.dp("/mac/generate", pcMacInput(retail, strings.Repeat("00", 8), "ISO9797_ALGORITHM1")),
		"ISO 9797 algorithm 3":       l.dp("/mac/generate", pcMacInput(retail, strings.Repeat("00", 8), "ISO9797_ALGORITHM3")),
		"HMAC_SHA256 as algorithm":   l.dp("/mac/generate", pcMacInput(blockHMAC, "00", "HMAC_SHA256")),
		"unknown algorithm":          l.dp("/mac/generate", pcMacInput(cmac, "00", "GMAC")),
		"EMV MAC":                    l.dp("/mac/generate", union("EmvMac", map[string]any{"MajorKeyDerivationMode": "EMV_OPTION_A", "PrimaryAccountNumber": "1000000000000432", "PanSequenceNumber": "27", "SessionKeyDerivationMode": "VISA", "SessionKeyDerivationValue": map[string]any{"ApplicationTransactionCounter": "0001"}})),
		"DUKPT CMAC":                 l.dp("/mac/generate", union("DukptCmac", dukpt)),
		"DUKPT ISO 9797 algorithm 1": l.dp("/mac/generate", union("DukptIso9797Algorithm1", dukpt)),
		"DUKPT ISO 9797 algorithm 3": l.dp("/mac/generate", union("DukptIso9797Algorithm3", dukpt)),
		"empty attributes":           l.dp("/mac/generate", map[string]any{"KeyIdentifier": cmac, "MessageData": "00", "GenerationAttributes": map[string]any{}}),
		"CMAC with an HMAC key":      l.dp("/mac/generate", pcMacInput(hmacKey, "00", "CMAC")),
		"HMAC with a CMAC key":       l.dp("/mac/generate", pcMacInput(cmac, "00", "HMAC")),
		"HMAC with an AES HMAC key":  l.dp("/mac/generate", pcMacInput(blockHMAC, "00", "HMAC")),
		"CMAC with a retail MAC key": l.dp("/mac/generate", pcMacInput(retail, "00", "CMAC")),
		"verify-only key generates":  l.dp("/mac/generate", pcMacInput(verifyOnly, "00", "CMAC")),
		"unrestricted key generates": l.dp("/mac/generate", pcMacInput(unrestricted, "00", "CMAC")),
		"generate-only key verifies": l.dp("/mac/verify", pcVerifyInput(generateOnly, "00", mac, "CMAC")),
		"unrestricted key verifies":  l.dp("/mac/verify", pcVerifyInput(unrestricted, "00", mac, "CMAC")),
		"CMAC length 12":             l.dp("/mac/generate", pcMacInput(cmac, "00", "CMAC", "MacLength", 12)),
		"CMAC length 4":              l.dp("/mac/generate", pcMacInput(tdes, "00", "CMAC", "MacLength", 4)),
		"length below the model":     l.dp("/mac/generate", pcMacInput(cmac, "00", "CMAC", "MacLength", 3)),
		"length above the model":     l.dp("/mac/generate", pcMacInput(cmac, "00", "CMAC", "MacLength", 32)),
		"empty message":              l.dp("/mac/generate", pcMacInput(cmac, "", "CMAC")),
		"message not hexadecimal":    l.dp("/mac/generate", pcMacInput(cmac, "0g", "CMAC")),
		"verify without a MAC":       l.dp("/mac/verify", map[string]any{"KeyIdentifier": cmac, "MessageData": "00", "VerificationAttributes": map[string]any{"Algorithm": "CMAC"}}),
		"verify with an odd MAC":     l.dp("/mac/verify", pcVerifyInput(cmac, "00", "ABCDE", "CMAC")),
	} {
		expectNamed(t, name, r, 400, "ValidationException")
	}
	expectNamed(t, "generate-only key generates", l.dp("/mac/generate", pcMacInput(generateOnly, "00", "CMAC")), 200, "")
	other := str(l.dp("/mac/generate", pcMacInput(verifyOnly, "00", "CMAC")).body["Mac"])
	if other != "" {
		t.Fatal("a verify-only key generated a MAC")
	}
	wrong := "0" + mac[1:]
	if mac[0] == '0' {
		wrong = "1" + mac[1:]
	}
	for name, input := range map[string]map[string]any{
		"altered MAC":                  pcVerifyInput(cmac, "00", wrong, "CMAC"),
		"altered message":              pcVerifyInput(cmac, "01", mac, "CMAC"),
		"MAC of another key":           pcVerifyInput(generateOnly[:0]+tdes, "00", mac[:16], "CMAC"),
		"truncated MAC without length": pcVerifyInput(cmac, "00", mac[:16], "CMAC"),
		"whole MAC with length 16":     pcVerifyInput(cmac, "00", mac, "CMAC", "MacLength", 16),
		"truncated HMAC":               pcVerifyInput(hmacKey, "00", strings.Repeat("00", 16), "HMAC", "MacLength", 16),
	} {
		r := l.dp("/mac/verify", input)
		expectNamed(t, name, r, 400, "VerificationFailedException")
		if r.body["Reason"] != "INVALID_MAC" || str(r.body["Message"]) == "" || strings.Contains(r.raw, "KeyCheckValue") {
			t.Errorf("%s: %s", name, r.raw)
		}
	}
	expectNamed(t, "truncated MAC with its length", l.dp("/mac/verify", pcVerifyInput(cmac, "00", mac[:16], "CMAC", "MacLength", 16)), 200, "")
}

func pcCardInput(key, pan, member string, card map[string]any, extra ...any) map[string]any {
	input := map[string]any{"KeyIdentifier": key, "PrimaryAccountNumber": pan, "GenerationAttributes": map[string]any{member: card}}
	for i := 0; i+1 < len(extra); i += 2 {
		input[extra[i].(string)] = extra[i+1]
	}
	return input
}

func pcCardVerify(input map[string]any, data string) map[string]any {
	out := map[string]any{"ValidationData": data}
	for name, value := range input {
		if name == "GenerationAttributes" {
			name = "VerificationAttributes"
		}
		if name != "ValidationDataLength" {
			out[name] = value
		}
	}
	return out
}

// GenerateCardValidationData through the API reproduces the published CVV
// example, and CVV2 is the CVV of service code 000.
func TestPaymentCryptographyCardValidationData(t *testing.T) {
	l := newPCLab(t)
	cvk := l.key("TR31_C0_CARD_VERIFICATION_KEY", "TDES_2KEY", "Generate", "Verify")
	l.material(cvk, "0123456789abcdeffedcba9876543210")
	const pan = "4123456789012345"
	cvv1 := pcCardInput(cvk, pan, "CardVerificationValue1", map[string]any{"CardExpiryDate": "8701", "ServiceCode": "101"})
	generated := l.dp("/cardvalidationdata/generate", cvv1)
	expect(t, generated, 200, "")
	if len(generated.body) != 3 || generated.body["ValidationData"] != "561" || generated.body["KeyArn"] != cvk || generated.body["KeyCheckValue"] != "08D7B4" {
		t.Fatal(generated.raw)
	}
	verified := l.dp("/cardvalidationdata/verify", pcCardVerify(cvv1, "561"))
	expect(t, verified, 200, "")
	if len(verified.body) != 2 || verified.body["KeyArn"] != cvk || verified.body["KeyCheckValue"] != "08D7B4" {
		t.Fatal(verified.raw)
	}
	// Longer values extend the same digits.
	for length := 3; length <= 5; length++ {
		input := pcCardInput(cvk, pan, "CardVerificationValue1", map[string]any{"CardExpiryDate": "8701", "ServiceCode": "101"}, "ValidationDataLength", length)
		r := l.dp("/cardvalidationdata/generate", input)
		expect(t, r, 200, "")
		data := str(r.body["ValidationData"])
		if len(data) != length || !strings.HasPrefix(data, "561") {
			t.Fatal(r.raw)
		}
		expect(t, l.dp("/cardvalidationdata/verify", pcCardVerify(input, data)), 200, "")
	}
	// CVV2 equals CVV1 with service code 000 and differs from service code 101.
	cvv2 := pcCardInput(cvk, pan, "CardVerificationValue2", map[string]any{"CardExpiryDate": "8701"})
	second := l.dp("/cardvalidationdata/generate", cvv2)
	expect(t, second, 200, "")
	zero := l.dp("/cardvalidationdata/generate", pcCardInput(cvk, pan, "CardVerificationValue1", map[string]any{"CardExpiryDate": "8701", "ServiceCode": "000"}))
	want, _ := pcCVV(pcHex(t, "0123456789abcdeffedcba9876543210"), pan, "8701", "000", 3)
	if second.body["ValidationData"] != want || zero.body["ValidationData"] != want || want == "561" {
		t.Fatal(second.raw, zero.raw, want)
	}
	expect(t, l.dp("/cardvalidationdata/verify", pcCardVerify(cvv2, want)), 200, "")
	// The shortest and the longest account numbers are served.
	for _, account := range []string{"412345678901", "4123456789012345678"} {
		expectNamed(t, account, l.dp("/cardvalidationdata/generate", pcCardInput(cvk, account, "CardVerificationValue2", map[string]any{"CardExpiryDate": "8701"})), 200, "")
	}

	wrong := "562"
	for name, input := range map[string]map[string]any{
		"another value":         pcCardVerify(cvv1, wrong),
		"another expiry":        pcCardVerify(pcCardInput(cvk, pan, "CardVerificationValue1", map[string]any{"CardExpiryDate": "8702", "ServiceCode": "101"}), "561"),
		"another service code":  pcCardVerify(pcCardInput(cvk, pan, "CardVerificationValue1", map[string]any{"CardExpiryDate": "8701", "ServiceCode": "102"}), "561"),
		"another account":       pcCardVerify(pcCardInput(cvk, "4123456789012346", "CardVerificationValue1", map[string]any{"CardExpiryDate": "8701", "ServiceCode": "101"}), "561"),
		"CVV1 checked as CVV2":  pcCardVerify(cvv2, "561"),
		"four digits, last one": pcCardVerify(cvv1, "5610"[:3]+fmt.Sprint((int(l.cardDigit(cvv1, 4)[3]-'0')+1)%10)),
	} {
		r := l.dp("/cardvalidationdata/verify", input)
		expectNamed(t, name, r, 400, "VerificationFailedException")
		if r.body["Reason"] != "INVALID_VALIDATION_DATA" || str(r.body["Message"]) == "" {
			t.Errorf("%s: %s", name, r.raw)
		}
	}

	three := l.key("TR31_C0_CARD_VERIFICATION_KEY", "TDES_3KEY", "Generate", "Verify")
	aes := l.key("TR31_C0_CARD_VERIFICATION_KEY", "AES_128", "Generate", "Verify")
	verifyOnly := l.key("TR31_C0_CARD_VERIFICATION_KEY", "TDES_2KEY", "Verify")
	generateOnly := l.key("TR31_C0_CARD_VERIFICATION_KEY", "TDES_2KEY", "Generate")
	unrestricted := l.key("TR31_C0_CARD_VERIFICATION_KEY", "TDES_2KEY", "NoRestrictions")
	pinKey := l.key("TR31_V2_VISA_PIN_VERIFICATION_KEY", "TDES_2KEY", "Generate", "Verify")
	card := map[string]any{"CardExpiryDate": "8701"}
	dynamic := map[string]any{"PanSequenceNumber": "00", "CardExpiryDate": "8701", "ServiceCode": "101", "ApplicationTransactionCounter": "0001"}
	for name, r := range map[string]reply{
		"three-key TDES key":          l.dp("/cardvalidationdata/generate", pcCardInput(three, pan, "CardVerificationValue2", card)),
		"AES key":                     l.dp("/cardvalidationdata/generate", pcCardInput(aes, pan, "CardVerificationValue2", card)),
		"verify-only key generates":   l.dp("/cardvalidationdata/generate", pcCardInput(verifyOnly, pan, "CardVerificationValue2", card)),
		"verify-only key verifies":    l.dp("/cardvalidationdata/verify", pcCardVerify(pcCardInput(verifyOnly, pan, "CardVerificationValue2", card), "123")),
		"unrestricted key generates":  l.dp("/cardvalidationdata/generate", pcCardInput(unrestricted, pan, "CardVerificationValue2", card)),
		"PIN verification key":        l.dp("/cardvalidationdata/generate", pcCardInput(pinKey, pan, "CardVerificationValue2", card)),
		"AMEX CSC version 1":          l.dp("/cardvalidationdata/generate", pcCardInput(cvk, pan, "AmexCardSecurityCodeVersion1", card)),
		"AMEX CSC version 2":          l.dp("/cardvalidationdata/generate", pcCardInput(cvk, pan, "AmexCardSecurityCodeVersion2", map[string]any{"CardExpiryDate": "8701", "ServiceCode": "101"})),
		"cardholder verification":     l.dp("/cardvalidationdata/generate", pcCardInput(cvk, pan, "CardHolderVerificationValue", map[string]any{"UnpredictableNumber": "0001", "PanSequenceNumber": "00", "ApplicationTransactionCounter": "0001"})),
		"dynamic CVC":                 l.dp("/cardvalidationdata/generate", pcCardInput(cvk, pan, "DynamicCardVerificationCode", map[string]any{"UnpredictableNumber": "0001", "PanSequenceNumber": "00", "ApplicationTransactionCounter": "0001", "TrackData": "00"})),
		"dynamic CVV":                 l.dp("/cardvalidationdata/generate", pcCardInput(cvk, pan, "DynamicCardVerificationValue", dynamic)),
		"Discover dynamic CVC verify": l.dp("/cardvalidationdata/verify", pcCardVerify(pcCardInput(cvk, pan, "DiscoverDynamicCardVerificationCode", map[string]any{"CardExpiryDate": "8701", "UnpredictableNumber": "0001", "ApplicationTransactionCounter": "0001"}), "123")),
		"empty attributes":            l.dp("/cardvalidationdata/generate", map[string]any{"KeyIdentifier": cvk, "PrimaryAccountNumber": pan, "GenerationAttributes": map[string]any{}}),
		"length two":                  l.dp("/cardvalidationdata/generate", pcCardInput(cvk, pan, "CardVerificationValue2", card, "ValidationDataLength", 2)),
		"length six":                  l.dp("/cardvalidationdata/generate", pcCardInput(cvk, pan, "CardVerificationValue2", card, "ValidationDataLength", 6)),
		"short account":               l.dp("/cardvalidationdata/generate", pcCardInput(cvk, "41234567890", "CardVerificationValue2", card)),
		"long account":                l.dp("/cardvalidationdata/generate", pcCardInput(cvk, "41234567890123456789", "CardVerificationValue2", card)),
		"account with a letter":       l.dp("/cardvalidationdata/generate", pcCardInput(cvk, "41234567890x2345", "CardVerificationValue2", card)),
		"expiry of three digits":      l.dp("/cardvalidationdata/generate", pcCardInput(cvk, pan, "CardVerificationValue2", map[string]any{"CardExpiryDate": "870"})),
		"service code of two digits":  l.dp("/cardvalidationdata/generate", pcCardInput(cvk, pan, "CardVerificationValue1", map[string]any{"CardExpiryDate": "8701", "ServiceCode": "10"})),
		"CVV1 without service code":   l.dp("/cardvalidationdata/generate", pcCardInput(cvk, pan, "CardVerificationValue1", card)),
		"verify two digits":           l.dp("/cardvalidationdata/verify", pcCardVerify(cvv1, "56")),
		"verify six digits":           l.dp("/cardvalidationdata/verify", pcCardVerify(cvv1, "561000")),
		"verify letters":              l.dp("/cardvalidationdata/verify", pcCardVerify(cvv1, "56a")),
	} {
		expectNamed(t, name, r, 400, "ValidationException")
	}
	// A key with Generate alone both generates and verifies, as the user guide table lists.
	only := pcCardInput(generateOnly, pan, "CardVerificationValue2", card)
	made := l.dp("/cardvalidationdata/generate", only)
	expect(t, made, 200, "")
	expect(t, l.dp("/cardvalidationdata/verify", pcCardVerify(only, str(made.body["ValidationData"]))), 200, "")
}

// cardDigit returns the validation data of the given length for an input.
func (l *pcLab) cardDigit(input map[string]any, length int) string {
	l.t.Helper()
	sized := map[string]any{"ValidationDataLength": length}
	for name, value := range input {
		sized[name] = value
	}
	r := l.dp("/cardvalidationdata/generate", sized)
	expect(l.t, r, 200, "")
	return str(r.body["ValidationData"])
}
