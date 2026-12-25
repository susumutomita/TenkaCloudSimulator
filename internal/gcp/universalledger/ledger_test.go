package universalledger

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// message serializes fields given as number, value pairs.
func message(fields ...any) []byte {
	var out []byte
	for i := 0; i < len(fields); i += 2 {
		number := uint64(fields[i].(int))
		bytes := func(data []byte) {
			out = binary.AppendUvarint(binary.AppendUvarint(out, number<<3|2), uint64(len(data)))
			out = append(out, data...)
		}
		switch v := fields[i+1].(type) {
		case int:
			out = binary.AppendUvarint(binary.AppendUvarint(out, number<<3), uint64(v))
		case string:
			bytes([]byte(v))
		case []byte:
			bytes(v)
		}
	}
	return out
}

func tokens(n int) []byte { return message(1, n) }

type party struct {
	id       string
	key      *ecdsa.PrivateKey
	sequence int
}

func (p *party) public() string {
	der, _ := x509.MarshalPKIXPublicKey(&p.key.PublicKey)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func (p *party) sign(data []byte) []byte {
	digest := sha256.Sum256(data)
	signature, _ := ecdsa.SignASN1(rand.Reader, p.key, digest[:])
	return signature
}

type bench struct {
	*testing.T
	h *Handler
}

func (b *bench) newParty() *party {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		b.Fatal(err)
	}
	return &party{key: key}
}

func (b *bench) call(method, action string, body any) (int, map[string]any) {
	b.Helper()
	text, _ := json.Marshal(body)
	if body == nil {
		text = nil
	}
	w := httptest.NewRecorder()
	b.h.ServeHTTP(w, httptest.NewRequest(method, Prefix+"projects/demo/locations/"+Location+"/endpoints/"+Network+action, strings.NewReader(string(text))))
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		b.Fatal(err)
	}
	return w.Code, out
}

// client is a ClientTransaction of one kind.
func client(from *party, sequence int, kind int, body []byte, also ...*party) []byte {
	out := message(kind, body, 11, from.id, 9, Network, 3, sequence)
	for _, p := range also {
		out = append(out, message(12, p.id)...)
	}
	return out
}

func signed(data, toSign []byte, from *party, also ...*party) []byte {
	out := message(1, data, 3, from.sign(toSign))
	for _, p := range also {
		out = append(out, message(4, p.sign(toSign))...)
	}
	return out
}

// unit is a signed transaction for a chain.
func unit(from *party, kind int, body []byte) []byte {
	data := message(kind, body, 11, from.id, 9, Network, 7, 1)
	return signed(data, data, from)
}

func chain(from *party, units [][]byte, signers ...*party) []byte {
	var body, digests []byte
	for _, u := range units {
		sum := sha256.Sum256(u)
		body, digests = append(body, message(1, u)...), append(digests, sum[:]...)
	}
	data := client(from, from.sequence, 8, body, signers...)
	sum := sha256.Sum256(data)
	return signed(data, append(sum[:], digests...), from, signers...)
}

func (b *bench) submit(raw []byte) (int, map[string]any) {
	return b.call("POST", ":submitTransaction", map[string]any{"serializedSignedTransaction": raw})
}

// run submits a transaction that the ledger accepts, and returns its status, its
// message and the ID of an account that it created.
func (b *bench) run(from *party, kind int, body []byte, also ...*party) (int, string, string) {
	b.Helper()
	data := client(from, from.sequence, kind, body, also...)
	return b.finish(from, signed(data, data, from, also...))
}

func (b *bench) finish(from *party, raw []byte) (int, string, string) {
	b.Helper()
	code, out := b.submit(raw)
	if code != 200 {
		b.Fatalf("submit: %d %v", code, out)
	}
	from.sequence++
	code, out = b.call("GET", ":queryTransactionState?transactionDigestHex="+out["transactionDigestHex"].(string), nil)
	if code != 200 {
		b.Fatalf("state: %d %v", code, out)
	}
	certificate := out["transactionAttempts"].([]any)[0].(map[string]any)["proofOfInclusion"].(map[string]any)["transactionCertificate"].(map[string]any)
	status := certificate["transactionEffects"].(map[string]any)["status"].(map[string]any)
	text, id := "", ""
	if m, ok := status["message"].(string); ok {
		raw, _ := base64.StdEncoding.DecodeString(m)
		text = string(raw)
	}
	for _, event := range certificate["events"].([]any) {
		id = event.(map[string]any)["attributes"].([]any)[0].(map[string]any)["value"].(string)
	}
	return int(status["code"].(float64)), text, id
}

func (b *bench) must(from *party, kind int, body []byte, also ...*party) string {
	b.Helper()
	code, text, id := b.run(from, kind, body, also...)
	if code != 0 {
		b.Fatalf("kind %d failed: %d %s", kind, code, text)
	}
	return id
}

func (b *bench) fails(want string, from *party, kind int, body []byte, also ...*party) {
	b.Helper()
	if code, text, _ := b.run(from, kind, body, also...); code == 0 || !strings.Contains(text, want) {
		b.Errorf("kind %d: %d %q, want a failure with %q", kind, code, text, want)
	}
}

// read queries an account, signed by a party or anonymously, and returns its details.
func (b *bench) read(id string, by *party, round int) (map[string]any, map[string]any) {
	b.Helper()
	query := message(3, message(1, id, 2, round))
	request := message(1, query)
	if by != nil {
		query = append(query, message(1, by.id, 2, message(1, int(time.Now().Add(time.Minute).Unix())))...)
		request = message(1, query, 2, by.sign(query))
	}
	code, out := b.call("POST", ":queryData", map[string]any{"serializedSignedQueryRequest": request})
	if code != 200 {
		b.Fatalf("query: %d %v", code, out)
	}
	for name, details := range out["account"].(map[string]any) {
		if strings.HasSuffix(name, "Details") {
			return details.(map[string]any), out
		}
	}
	b.Fatal("no details")
	return nil, nil
}

func (b *bench) balance(p *party, round int) string {
	b.Helper()
	details, _ := b.read(p.id, p, round)
	return details["balance"].(map[string]any)["value"].(string)
}

// world is a currency with two token managers, and one user of each.
type world struct {
	platform, operator, house, bankA, bankB, manager, ana, ben *party
}

func (b *bench) world(mode int) world {
	b.Helper()
	w := world{&party{}, b.newParty(), b.newParty(), b.newParty(), b.newParty(), b.newParty(), b.newParty(), b.newParty()}
	w.platform = b.newParty()
	w.platform.id = genesisID
	store, err := core.New(":memory:")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { store.Close() })
	b.h, err = New(store.Database(), Config{Project: "demo", Number: "1", Owner: "owner", OperatorKey: []byte(w.platform.public()),
		Subject: func(context.Context) (string, bool) { return "owner", true }})
	if err != nil {
		b.Fatal(err)
	}
	w.operator.id = b.must(w.platform, 14, message(1, w.operator.public(), 4, keyPEMP256, 5, "USD"))
	w.house.id = b.must(w.operator, 16, message(1, w.house.public(), 6, keyPEMP256, 5, mode))
	w.bankA.id = b.must(w.operator, 18, message(1, w.bankA.public(), 5, keyPEMP256))
	w.bankB.id = b.must(w.operator, 18, message(1, w.bankB.public(), 5, keyPEMP256))
	w.manager.id = b.must(w.operator, 17, message(1, w.manager.public(), 5, keyPEMP256, 3, w.bankA.id))
	both := string([]byte{rolePayer, roleReceiver})
	w.ana.id = b.must(w.manager, 24, message(1, w.ana.public(), 6, keyPEMP256, 2, both))
	w.ben.id = b.must(w.manager, 24, message(1, w.ben.public(), 6, keyPEMP256, 2, both, 7, w.bankB.id))
	b.must(w.house, 19, message(3, w.bankA.id, 2, tokens(100)))
	b.must(w.bankA, 22, message(1, tokens(80), 3, w.ana.id))
	return w
}

func issued(b *bench, p *party) string {
	details, _ := b.read(p.id, p, 0)
	return fmt.Sprint(details["issuedTokens"].(map[string]any)["value"], "/", details["issuanceLimit"].(map[string]any)["value"])
}

func TestTokensFollowTheRules(t *testing.T) {
	b := &bench{T: t}
	w := b.world(modeDeferred)
	b.fails("issuance limit", w.bankA, 22, message(1, tokens(21), 3, w.ana.id))
	b.fails("another token manager", w.bankA, 22, message(1, tokens(1), 3, w.ben.id))
	b.fails("not sufficient", w.ana, 30, message(4, w.ben.id, 2, tokens(81)))
	b.fails("must be a user account", w.bankA, 30, message(4, w.ben.id, 2, tokens(1)))
	b.must(w.ana, 30, message(4, w.ben.id, 2, tokens(50)))
	if a, c := b.balance(w.ana, 0), b.balance(w.ben, 0); a != "30" || c != "50" {
		t.Errorf("balances %s, %s", a, c)
	}
	// The first round of the transfer's predecessor still shows the old balance.
	_, now := b.read(w.ana.id, nil, 0)
	round := 0
	fmt.Sscan(now["account"].(map[string]any)["roundId"].(string), &round)
	if old := b.balance(w.ana, round-1); old != "80" {
		t.Errorf("balance before the transfer = %s", old)
	}

	// The transfer leaves a debt between the token managers until it is settled.
	b.fails("settled first", w.bankB, 23, message(1, tokens(50), 3, w.ben.id), w.ben)
	debts, _ := b.read(w.house.id, w.house, 0)
	if got := fmt.Sprint(debts["balances"]); !strings.Contains(got, "value:50") || !strings.Contains(got, "balancePayerId:"+w.bankA.id) {
		t.Errorf("debts = %s", got)
	}
	settle := func(n int) []byte { return message(6, w.bankA.id, 7, w.bankB.id, 3, tokens(n), 5, round) }
	b.fails("does not owe", w.house, 21, settle(51))
	b.must(w.house, 21, settle(50))
	if a, c := issued(b, w.bankA), issued(b, w.bankB); a != "30/50" || c != "50/50" {
		t.Errorf("issued/limit after the settlement = %s, %s", a, c)
	}
	b.fails("must sign", w.bankB, 23, message(1, tokens(50), 3, w.ben.id))
	b.must(w.bankB, 23, message(1, tokens(50), 3, w.ben.id), w.ben)
	b.fails("below the tokens", w.house, 20, message(3, w.bankA.id, 2, tokens(21)))

	b.must(w.manager, 28, message(3, w.ben.id, 2, roleReceiver))
	b.fails("ROLE_RECEIVER", w.ana, 30, message(4, w.ben.id, 2, tokens(1)))
	b.must(w.manager, 25, message(2, w.ana.id))
	b.fails("not active", w.ana, 30, message(4, w.ana.id, 2, tokens(1)))

	// Amounts are for the account and its managers.
	if details, out := b.read(w.ana.id, w.ben, 0); details["balance"] != nil || !strings.Contains(fmt.Sprint(out["redactedFields"]), "account.userDetails.balance") {
		t.Errorf("another user reads %v", out)
	}
	if details, _ := b.read(w.ana.id, w.manager, 0); details["balance"] == nil {
		t.Error("the account manager cannot read the balance")
	}
	if code, out := b.call("GET", ":queryAccount?accountId="+w.ana.id, nil); code != 501 {
		t.Errorf("the deprecated query: %d %v", code, out)
	}
}

func TestInstantSettlementMovesReserves(t *testing.T) {
	b := &bench{T: t}
	w := b.world(modeInstant)
	b.must(w.ana, 30, message(4, w.ben.id, 2, tokens(50)))
	if a, c := issued(b, w.bankA), issued(b, w.bankB); a != "30/50" || c != "50/50" {
		t.Errorf("issued/limit = %s, %s", a, c)
	}
}

func TestOnlySignedTransactionsRunAndOnlyOnce(t *testing.T) {
	b := &bench{T: t}
	w := b.world(modeDeferred)
	pay := message(4, w.ben.id, 2, tokens(10))
	rejected := func(name string, raw []byte) {
		t.Helper()
		if code, out := b.submit(raw); code != 400 && code != 501 {
			t.Errorf("%s: %d %v", name, code, out)
		}
	}
	good := client(w.ana, w.ana.sequence, 30, pay)
	rejected("signed by another account", signed(good, good, w.ben))
	rejected("changed after the signature", signed(client(w.ana, w.ana.sequence, 30, message(4, w.ben.id, 2, tokens(11))), good, w.ana))
	late := client(w.ana, w.ana.sequence+1, 30, pay)
	rejected("later sequence number", signed(late, late, w.ana))
	other := message(30, pay, 11, w.ana.id, 9, "mainnet")
	rejected("another network", signed(other, other, w.ana))
	unknown := client(w.ana, w.ana.sequence, 30, append(message(99, 1), pay...))
	rejected("unknown field", signed(unknown, unknown, w.ana))
	padded := client(w.manager, w.manager.sequence, 24, message(1, "x\n"+w.ana.public(), 6, keyPEMP256))
	rejected("text before a key", signed(padded, padded, w.manager))
	contract := client(w.ana, w.ana.sequence, 33, message(5, "x"))
	rejected("contract", signed(contract, contract, w.ana))

	raw := signed(good, good, w.ana)
	b.finish(w.ana, raw)
	if code, _ := b.submit(raw); code != 200 || b.balance(w.ana, 0) != "70" {
		t.Errorf("the same transaction again: %d, balance %s", code, b.balance(w.ana, 0))
	}
	rejected("the same content with a new signature", signed(good, good, w.ana))

	// A chain succeeds or fails as a whole, and all signers of its units sign it.
	units := func(second int) [][]byte {
		return [][]byte{unit(w.ana, 30, message(4, w.ben.id, 2, tokens(70))), unit(w.ben, 30, message(4, w.ana.id, 2, tokens(second)))}
	}
	rejected("chain without the consent of a signer", chain(w.manager, units(5), w.ana))
	// The sequence number does not refuse this one: that of an unused account is 0, as in a unit.
	rejected("unit on its own", unit(w.ben, 30, message(4, w.ana.id, 2, tokens(1))))
	if code, text, _ := b.finish(w.manager, chain(w.manager, units(81), w.ana, w.ben)); code == 0 || b.balance(w.ana, 0) != "70" {
		t.Errorf("failed chain: %d %s, balance %s", code, text, b.balance(w.ana, 0))
	}
	if code, text, _ := b.finish(w.manager, chain(w.manager, units(80), w.ana, w.ben)); code != 0 || b.balance(w.ana, 0) != "80" {
		t.Errorf("chain: %d %s, balance %s", code, text, b.balance(w.ana, 0))
	}
}

func TestReplacedKeysAndOperatorsLoseTheirPower(t *testing.T) {
	b := &bench{T: t}
	w := b.world(modeDeferred)
	other := &party{id: w.ana.id, key: b.newParty().key}
	alternate := func(raw []byte) []byte { return append(raw, message(5, 2)...) }
	b.must(w.ana, 37, message(1, 2, 2, other.public(), 3, keyPEMP256))
	b.fails("holds the key", w.ana, 36, message(1, 1))
	// Each of these units removes the key that signs the other one. When the
	// second one runs, its key is gone, so the chain fails and both keys stay.
	lost := chain(w.ana, [][]byte{alternate(unit(other, 36, message(1, 1))), unit(w.ana, 36, message(1, 2))})
	if code, text, _ := b.finish(w.ana, lost); code == 0 || !strings.Contains(text, "does not match its key") {
		t.Errorf("a chain that removes both keys: %d %q", code, text)
	}
	data := client(w.ana, w.ana.sequence, 36, message(1, 1))
	if code, text, _ := b.finish(w.ana, alternate(signed(data, data, other))); code != 0 {
		t.Errorf("the alternate key removes the primary one: %d %q", code, text)
	}
	data = client(w.ana, w.ana.sequence, 30, message(4, w.ben.id, 2, tokens(1)))
	if code, out := b.submit(signed(data, data, w.ana)); code != 400 {
		t.Errorf("a removed key signs: %d %v", code, out)
	}

	// A replaced operator reads no amounts, also not those of its own time.
	details, out := b.read(w.bankA.id, w.operator, 0)
	if details["issuedTokens"] == nil {
		t.Error("the operator cannot read the issued tokens")
	}
	round, _ := strconv.Atoi(out["account"].(map[string]any)["roundId"].(string))
	next := b.newParty()
	next.id = b.must(w.platform, 15, message(1, next.public(), 5, keyPEMP256, 6, w.operator.id))
	for _, at := range []int{0, round} {
		if details, _ := b.read(w.bankA.id, w.operator, at); details["issuedTokens"] != nil {
			t.Errorf("the replaced operator reads round %d: %v", at, details)
		}
		if details, _ := b.read(w.bankA.id, next, at); details["issuedTokens"] == nil {
			t.Errorf("the new operator cannot read round %d", at)
		}
	}
}
