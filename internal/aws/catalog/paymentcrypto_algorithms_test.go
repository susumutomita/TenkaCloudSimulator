package catalog

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
)

func pcHex(t *testing.T, text string) []byte {
	t.Helper()
	out, err := hex.DecodeString(strings.ReplaceAll(text, " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The block modes reproduce the examples of NIST SP 800-38A (AES, sections
// F.1.1, F.1.5 and F.2.1) and of NIST SP 800-67 Appendix B (TDES).
func TestPaymentCryptographyBlockModesMatchPublishedVectors(t *testing.T) {
	plain := "6bc1bee22e409f96e93d7e117393172a ae2d8a571e03ac9c9eb76fac45af8e51"
	for _, c := range []struct {
		name, algorithm, key, mode, iv, plain, cipher string
	}{
		{"AES-128 ECB", "AES_128", "2b7e151628aed2a6abf7158809cf4f3c", "ECB", "", plain, "3ad77bb40d7a3660a89ecaf32466ef97 f5d3d58503b9699de785895a96fdbaaf"},
		{"AES-256 ECB", "AES_256", "603deb1015ca71be2b73aef0857d7781 1f352c073b6108d72d9810a30914dff4", "ECB", "", plain, "f3eed1bdb5d2a03c064b5a7e3db181f8 591ccb10d410ed26dc5ba74a31362870"},
		{"AES-128 CBC", "AES_128", "2b7e151628aed2a6abf7158809cf4f3c", "CBC", "000102030405060708090a0b0c0d0e0f", plain, "7649abac8119b246cee98e9b12e9197d 5086cb9b507219ee95db113a917678b2"},
		{"TDES three-key ECB", "TDES_3KEY", "0123456789abcdef 23456789abcdef01 456789abcdef0123", "ECB", "", "5468652071756663 6b2062726f776e20 666f78206a756d70", "a826fd8ce53b855f cce21c8112256fe6 68d5c05dd9b6b900"},
	} {
		block, err := pcBlockCipher(c.algorithm, pcHex(t, c.key))
		if err != nil {
			t.Fatal(c.name, err)
		}
		iv := pcHex(t, c.iv)
		got := pcCrypt(block, c.mode, iv, pcHex(t, c.plain), true)
		if !bytes.Equal(got, pcHex(t, c.cipher)) {
			t.Errorf("%s: encrypted to %x", c.name, got)
		}
		if back := pcCrypt(block, c.mode, iv, got, false); !bytes.Equal(back, pcHex(t, c.plain)) {
			t.Errorf("%s: decrypted to %x", c.name, back)
		}
	}
	// Two-key TDES is three-key TDES whose third key repeats the first.
	two, err := pcBlockCipher("TDES_2KEY", pcHex(t, "0123456789abcdef 23456789abcdef01"))
	if err != nil {
		t.Fatal(err)
	}
	three, _ := pcBlockCipher("TDES_3KEY", pcHex(t, "0123456789abcdef 23456789abcdef01 0123456789abcdef"))
	data := pcHex(t, "5468652071756663")
	if a, b := pcCrypt(two, "ECB", nil, data, true), pcCrypt(three, "ECB", nil, data, true); !bytes.Equal(a, b) {
		t.Fatalf("two-key TDES %x differs from K1,K2,K1 %x", a, b)
	}
	for _, c := range [][2]string{{"TDES_2KEY", "0123456789abcdef"}, {"AES_128", "00"}, {"HMAC_SHA256", strings.Repeat("00", 32)}, {"RSA_2048", ""}} {
		if _, err := pcBlockCipher(c[0], pcHex(t, c[1])); err == nil {
			t.Errorf("%s accepted %d key bytes as a block cipher key", c[0], len(c[1])/2)
		}
	}
}

// CMAC reproduces RFC 4493 section 4 (AES-128) and the TDES examples of
// NIST SP 800-38B Appendix D (three-key and two-key).
func TestPaymentCryptographyCMACMatchesPublishedVectors(t *testing.T) {
	message := "6bc1bee22e409f96e93d7e117393172a ae2d8a571e03ac9c9eb76fac45af8e51 30c81c46a35ce411e5fbc1191a0a52ef f69f2445df4f9b17ad2b417be66c3710"
	for _, c := range []struct {
		algorithm, key string
		bytes          int
		mac            string
	}{
		{"AES_128", "2b7e151628aed2a6abf7158809cf4f3c", 0, "bb1d6929e95937287fa37d129b756746"},
		{"AES_128", "2b7e151628aed2a6abf7158809cf4f3c", 16, "070a16b46b4d4144f79bdd9dd04a287c"},
		{"AES_128", "2b7e151628aed2a6abf7158809cf4f3c", 40, "dfa66747de9ae63030ca32611497c827"},
		{"AES_128", "2b7e151628aed2a6abf7158809cf4f3c", 64, "51f0bebf7e3b9d92fc49741779363cfe"},
		{"TDES_3KEY", "8aa83bf8cbda1062 0bc1bf19fbb6cd58 bc313d4a371ca8b5", 0, "b7a688e122ffaf95"},
		{"TDES_3KEY", "8aa83bf8cbda1062 0bc1bf19fbb6cd58 bc313d4a371ca8b5", 8, "8e8f293136283797"},
		{"TDES_3KEY", "8aa83bf8cbda1062 0bc1bf19fbb6cd58 bc313d4a371ca8b5", 20, "743ddbe0ce2dc2ed"},
		{"TDES_3KEY", "8aa83bf8cbda1062 0bc1bf19fbb6cd58 bc313d4a371ca8b5", 32, "33e6b1092400eae5"},
		{"TDES_2KEY", "4cf15134a2850dd5 8a3d10ba80570d38", 0, "bd2ebf9a3ba00361"},
		{"TDES_2KEY", "4cf15134a2850dd5 8a3d10ba80570d38", 8, "4ff2ab813c53ce83"},
		{"TDES_2KEY", "4cf15134a2850dd5 8a3d10ba80570d38", 20, "62dd1b471902bd4e"},
		{"TDES_2KEY", "4cf15134a2850dd5 8a3d10ba80570d38", 32, "31b1e431dabc4eb8"},
	} {
		block, err := pcBlockCipher(c.algorithm, pcHex(t, c.key))
		if err != nil {
			t.Fatal(err)
		}
		if got := hex.EncodeToString(pcCMAC(block, pcHex(t, message)[:c.bytes])); got != c.mac {
			t.Errorf("%s over %d bytes: %s, want %s", c.algorithm, c.bytes, got, c.mac)
		}
	}
}

// HMAC reproduces test case 1 of RFC 4231 for the four hashes.
func TestPaymentCryptographyHMACMatchesRFC4231(t *testing.T) {
	key, message := bytes.Repeat([]byte{0x0b}, 20), []byte("Hi There")
	for algorithm, want := range map[string]string{
		"HMAC_SHA224": "896fb1128abbdf196832107cd49df33f47b4b1169912ba4f53684b22",
		"HMAC_SHA256": "b0344c61d8db38535ca8afceaf0bf12b881dc200c9833da726e9376c2e32cff7",
		"HMAC_SHA384": "afd03944d84895626b0825f4ab46907f15f9dadbe4101ec682aa034c7cebc59cfaea9ea9076ede7f4af152e8b2fa9cb6",
		"HMAC_SHA512": "87aa7cdea5ef619d4ff0b4241a1d6cb02379f4e2ce4ec2787ad0b30545e17cdedaa833b7d6b8a702038b274eaea3f4e4be9d914eeb61f1702e696c203a126854",
	} {
		if got := hex.EncodeToString(pcHMACSum(pcHash(algorithm), key, message)); got != want {
			t.Errorf("%s: %s", algorithm, got)
		}
		// A stored key of another length than the algorithm's is refused.
		if _, err := pcHMAC(algorithm, key, message); err == nil {
			t.Errorf("%s computed an HMAC with 20 key bytes", algorithm)
		}
	}
	if pcHash("AES_128") != nil {
		t.Fatal("AES_128 names a hash")
	}
}

// The card verification value reproduces the widely published example of the
// algorithm: account 4123456789012345, expiry 8701, service code 101 and the
// key 0123456789ABCDEF FEDCBA9876543210 give 561.
func TestPaymentCryptographyCVVMatchesPublishedExample(t *testing.T) {
	key := pcHex(t, "0123456789abcdef fedcba9876543210")
	got, err := pcCVV(key, "4123456789012345", "8701", "101", 3)
	if err != nil || got != "561" {
		t.Fatalf("CVV %q %v", got, err)
	}
	// Five digits continue the same decimalization: the decimal digits of
	// the result first, then its letters less ten.
	five, _ := pcCVV(key, "4123456789012345", "8701", "101", 5)
	if !strings.HasPrefix(five, "561") || len(five) != 5 || strings.Trim(five, "0123456789") != "" {
		t.Fatalf("five digits %q", five)
	}
	for _, bad := range []struct {
		key           []byte
		pan, exp, svc string
	}{
		{key[:8], "4123456789012345", "8701", "101"},
		{key, "41234567890123454123456789012", "8701", "101"},
		{key, "41234567890x2345", "8701", "101"},
	} {
		if _, err := pcCVV(bad.key, bad.pan, bad.exp, bad.svc, 3); err == nil {
			t.Errorf("accepted %d key bytes and account %s", len(bad.key), bad.pan)
		}
	}
}

// Key check values: the ANSI X9.24 value of the example key is the published
// 08D7B4; the AES and HMAC values are the leftmost three bytes of the CMAC
// of sixteen zero bytes and of the HMAC of an empty message.
func TestPaymentCryptographyKeyCheckValues(t *testing.T) {
	if got, err := pcKCV("TDES_2KEY", pcHex(t, "0123456789abcdef fedcba9876543210")); err != nil || got != "08D7B4" {
		t.Fatalf("TDES KCV %q %v", got, err)
	}
	aesKey := pcHex(t, "2b7e151628aed2a6abf7158809cf4f3c")
	block, _ := pcBlockCipher("AES_128", aesKey)
	if got, _ := pcKCV("AES_128", aesKey); got != strings.ToUpper(hex.EncodeToString(pcCMAC(block, make([]byte, 16))[:3])) {
		t.Fatalf("AES KCV %q", got)
	}
	hmacKey := bytes.Repeat([]byte{0x0b}, 32)
	if got, _ := pcKCV("HMAC_SHA256", hmacKey); got != strings.ToUpper(hex.EncodeToString(pcHMACSum(pcHash("HMAC_SHA256"), hmacKey, nil)[:3])) {
		t.Fatalf("HMAC KCV %q", got)
	}
	for _, algorithm := range []string{"TDES_3KEY", "AES_256", "HMAC_SHA512"} {
		if _, err := pcKCV(algorithm, []byte{1, 2, 3}); err == nil {
			t.Errorf("%s computed a KCV of three key bytes", algorithm)
		}
	}
	if got := map[string]string{"TDES_3KEY": pcDefaultKCVAlgorithm("TDES_3KEY"), "AES_192": pcDefaultKCVAlgorithm("AES_192"), "HMAC_SHA384": pcDefaultKCVAlgorithm("HMAC_SHA384")}; got["TDES_3KEY"] != "ANSI_X9_24" || got["AES_192"] != "CMAC" || got["HMAC_SHA384"] != "HMAC" {
		t.Fatal(got)
	}
}

// Generated material has the algorithm's length; TDES material has odd
// parity in every byte and no repeated single-DES key.
func TestPaymentCryptographyGeneratedMaterial(t *testing.T) {
	for algorithm, size := range pcKeyBytes {
		for range 20 {
			key, err := pcNewMaterial(algorithm)
			if err != nil || len(key) != size {
				t.Fatal(algorithm, len(key), err)
			}
			if !pcIsTDES(algorithm) {
				continue
			}
			for _, b := range key {
				ones := 0
				for bit := 0; bit < 8; bit++ {
					ones += int(b>>bit) & 1
				}
				if ones%2 != 1 {
					t.Fatalf("%s byte %02x has even parity", algorithm, b)
				}
			}
			if !pcDistinctDESKeys(key) {
				t.Fatalf("%s repeated a DES key: %x", algorithm, key)
			}
		}
	}
	if _, err := pcNewMaterial("RSA_2048"); err == nil {
		t.Fatal("generated RSA material")
	}
	if pcDistinctDESKeys(pcHex(t, "0123456789abcdef 0123456789abcdef")) || pcDistinctDESKeys(pcHex(t, "0123456789abcdef 23456789abcdef01 0123456789abcdef")) {
		t.Fatal("a repeated DES key passed as distinct")
	}
	parity := pcHex(t, "00 01 fe ff 80")
	pcOddParity(parity)
	if hex.EncodeToString(parity) != "0101fefe80" {
		t.Fatalf("parity %x", parity)
	}
}
