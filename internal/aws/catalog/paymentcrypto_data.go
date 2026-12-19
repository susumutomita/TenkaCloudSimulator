package catalog

import (
	"crypto/subtle"
	"encoding/hex"
	"strings"
	"time"
)

// The data plane serves three families of cryptographic requests with the
// local algorithms of paymentcrypto_algorithms.go. The allowed key usage,
// key algorithm and combinations of key modes of use of each operation are
// copied from the user guide page "Key types for specific data operations".
var (
	pcEncryptModes  = [][]string{{"Encrypt", "Wrap"}, {"Encrypt", "Decrypt", "Wrap", "Unwrap"}, {"NoRestrictions"}}
	pcDecryptModes  = [][]string{{"Decrypt", "Unwrap"}, {"Encrypt", "Decrypt", "Wrap", "Unwrap"}, {"NoRestrictions"}}
	pcMacGenerate   = [][]string{{"Generate"}, {"Generate", "Verify"}}
	pcMacVerify     = [][]string{{"Verify"}, {"Generate", "Verify"}}
	pcCardDataModes = [][]string{{"Generate"}, {"Generate", "Verify"}}
)

func pcUpperHex(data []byte) string { return strings.ToUpper(hex.EncodeToString(data)) }

// pcOnly returns the single member of a union the simulator serves, and
// refuses every other member by name.
func pcOnly(member string, union map[string]any, served ...string) (string, any, error) {
	for name, value := range union {
		if containsString(served, name) {
			return name, value, nil
		}
		return "", nil, invalid("%s.%s is not simulated; the simulator serves %s.", member, name, strings.Join(served, " and "))
	}
	return "", nil, invalid("%s must hold one member.", member)
}

// pcUsableKey authorizes a cryptographic request on the alias, when the
// request names one, and on the key, and returns the key only when it can be
// used: a key that is disabled or pending deletion "cannot be used in any
// cryptographic operation".
func (q *request) pcUsableKey(now time.Time) (*pcKey, error) {
	key, target, err := q.pcAuthorizedKey(dataText(q.input["KeyIdentifier"]), true, now)
	if err != nil {
		return nil, err
	}
	state, _ := key.state(now)
	switch {
	case state == "DELETE_COMPLETE":
		return nil, pcMissing(target.identifier)
	case state == "DELETE_PENDING":
		return nil, invalid("The key is pending deletion and cannot be used in a cryptographic operation.")
	case !key.enabled:
		return nil, invalid("The key is not enabled; call StartKeyUsage before using it.")
	}
	return key, nil
}

func (k *pcKey) require(operation, usage string, algorithms []string, modes [][]string) error {
	if k.usage != usage {
		return invalid("%s needs a key with KeyUsage %s; this key has %s.", operation, usage, k.usage)
	}
	if !containsString(algorithms, k.algorithm) {
		return invalid("%s does not accept a %s key for this algorithm.", operation, k.algorithm)
	}
	if !pcAllows(k.modes, modes) {
		return invalid("The KeyModesOfUse of this key do not permit %s.", operation)
	}
	return nil
}

func (q *request) pcDataOutput(key *pcKey, members map[string]any) (map[string]any, error) {
	members["KeyArn"], members["KeyCheckValue"] = key.arn, key.kcv
	return q.pcOutput(members)
}

func pcEncryptData(q *request) (map[string]any, error) { return q.pcCipher(true) }
func pcDecryptData(q *request) (map[string]any, error) { return q.pcCipher(false) }

// pcCipher encrypts or decrypts whole blocks with a symmetric data
// encryption key in ECB or CBC mode. The caller pads the data, as "Encrypt
// data" requires for symmetric keys.
func (q *request) pcCipher(encrypt bool) (map[string]any, error) {
	attributes, input, output, modes := "EncryptionAttributes", "PlainText", "CipherText", pcEncryptModes
	if !encrypt {
		attributes, input, output, modes = "DecryptionAttributes", "CipherText", "PlainText", pcDecryptModes
	}
	if _, sent := q.input["WrappedKey"]; sent {
		return nil, invalid("WrappedKey is not simulated: dynamic keys need TR-31 key blocks or ECDH key agreement.")
	}
	union, _ := q.input[attributes].(map[string]any)
	_, value, err := pcOnly(attributes, union, "Symmetric")
	if err != nil {
		return nil, err
	}
	symmetric, _ := value.(map[string]any)
	mode, _ := symmetric["Mode"].(string)
	if mode != "ECB" && mode != "CBC" {
		return nil, invalid("Mode %s is not simulated; the simulator serves ECB and CBC.", mode)
	}
	if _, sent := symmetric["PaddingType"]; sent {
		return nil, invalid("PaddingType applies to asymmetric keys and would be ignored for a symmetric key.")
	}
	vector, hasVector := symmetric["InitializationVector"].(string)
	if hasVector && mode == "ECB" {
		return nil, invalid("InitializationVector would be ignored in ECB mode.")
	}
	now := q.now()
	key, err := q.pcUsableKey(now)
	if err != nil {
		return nil, err
	}
	if err := key.require(q.op.Name, "TR31_D0_SYMMETRIC_DATA_ENCRYPTION_KEY", pcBlockKey, modes); err != nil {
		return nil, err
	}
	block, err := pcBlockCipher(key.algorithm, key.material)
	if err != nil {
		return nil, err
	}
	data, _ := hex.DecodeString(dataText(q.input[input]))
	if len(data)%block.BlockSize() != 0 {
		return nil, invalid("%s must be a multiple of %d bytes for a %s key; pad the data before the call.", input, block.BlockSize(), key.algorithm)
	}
	iv := make([]byte, block.BlockSize())
	if hasVector {
		if iv, _ = hex.DecodeString(vector); len(iv) != block.BlockSize() {
			return nil, invalid("InitializationVector must be %d bytes for a %s key.", block.BlockSize(), key.algorithm)
		}
	}
	return q.pcDataOutput(key, map[string]any{output: pcUpperHex(pcCrypt(block, mode, iv, data, encrypt))})
}

// pcMAC computes the MAC a request asks for, as upper-case hexadecimal.
// HMAC returns the whole hash output: MacLength has no effect on it, as
// "Generate MAC" states. CMAC returns the whole block, or its leftmost
// MacLength hexadecimal characters.
func (q *request) pcMAC(attributes string, modes [][]string, now time.Time) (*pcKey, string, error) {
	union, _ := q.input[attributes].(map[string]any)
	_, value, err := pcOnly(attributes, union, "Algorithm")
	if err != nil {
		return nil, "", err
	}
	algorithm, _ := value.(string)
	if algorithm != "HMAC" && algorithm != "CMAC" {
		return nil, "", invalid("MAC algorithm %s is not simulated; the simulator serves HMAC and CMAC.", algorithm)
	}
	key, err := q.pcUsableKey(now)
	if err != nil {
		return nil, "", err
	}
	message, _ := hex.DecodeString(dataText(q.input["MessageData"]))
	if algorithm == "HMAC" {
		if err := key.require(q.op.Name, "TR31_M7_HMAC_KEY", []string{"HMAC_SHA224", "HMAC_SHA256", "HMAC_SHA384", "HMAC_SHA512"}, modes); err != nil {
			return nil, "", err
		}
		mac, err := pcHMAC(key.algorithm, key.material, message)
		return key, pcUpperHex(mac), err
	}
	if err := key.require(q.op.Name, "TR31_M6_ISO_9797_5_CMAC_KEY", pcBlockKey, modes); err != nil {
		return nil, "", err
	}
	block, err := pcBlockCipher(key.algorithm, key.material)
	if err != nil {
		return nil, "", err
	}
	mac := pcUpperHex(pcCMAC(block, message))
	if length, sent := q.input["MacLength"].(int64); sent {
		if length != 8 && length != 16 {
			return nil, "", invalid("MacLength of a CMAC is 8 or 16 hexadecimal characters.")
		}
		mac = mac[:length]
	}
	return key, mac, nil
}

func pcGenerateMac(q *request) (map[string]any, error) {
	key, mac, err := q.pcMAC("GenerationAttributes", pcMacGenerate, q.now())
	if err != nil {
		return nil, err
	}
	return q.pcDataOutput(key, map[string]any{"Mac": mac})
}

func pcVerificationFailed(reason, message string) error {
	return &fault{kind: "validation", code: "VerificationFailedException", message: message, fields: map[string]any{"Reason": reason}}
}

func pcSameText(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(strings.ToUpper(a)), []byte(strings.ToUpper(b))) == 1
}

func pcVerifyMac(q *request) (map[string]any, error) {
	key, mac, err := q.pcMAC("VerificationAttributes", pcMacVerify, q.now())
	if err != nil {
		return nil, err
	}
	if !pcSameText(mac, dataText(q.input["Mac"])) {
		return nil, pcVerificationFailed("INVALID_MAC", "MAC verification failed.")
	}
	return q.pcDataOutput(key, map[string]any{})
}

// pcCardData computes the CVV or CVV2 a request describes. length is the
// number of digits wanted.
func (q *request) pcCardData(attributes string, length int, now time.Time) (*pcKey, string, error) {
	union, _ := q.input[attributes].(map[string]any)
	name, value, err := pcOnly(attributes, union, "CardVerificationValue1", "CardVerificationValue2")
	if err != nil {
		return nil, "", err
	}
	card, _ := value.(map[string]any)
	service := "000"
	if name == "CardVerificationValue1" {
		service, _ = card["ServiceCode"].(string)
	}
	key, err := q.pcUsableKey(now)
	if err != nil {
		return nil, "", err
	}
	if err := key.require(q.op.Name, "TR31_C0_CARD_VERIFICATION_KEY", []string{"TDES_2KEY"}, pcCardDataModes); err != nil {
		return nil, "", err
	}
	data, err := pcCVV(key.material, dataText(q.input["PrimaryAccountNumber"]), dataText(card["CardExpiryDate"]), service, length)
	return key, data, err
}

func pcGenerateCardValidationData(q *request) (map[string]any, error) {
	length := int64(3)
	if n, sent := q.input["ValidationDataLength"].(int64); sent {
		length = n
	}
	key, data, err := q.pcCardData("GenerationAttributes", int(length), q.now())
	if err != nil {
		return nil, err
	}
	return q.pcDataOutput(key, map[string]any{"ValidationData": data})
}

func pcVerifyCardValidationData(q *request) (map[string]any, error) {
	supplied := dataText(q.input["ValidationData"])
	key, data, err := q.pcCardData("VerificationAttributes", len(supplied), q.now())
	if err != nil {
		return nil, err
	}
	if !pcSameText(data, supplied) {
		return nil, pcVerificationFailed("INVALID_VALIDATION_DATA", "Card validation data verification failed.")
	}
	return q.pcDataOutput(key, map[string]any{})
}
