package universalledger

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/protowire"
)

// Clients sign serialized messages, so the ledger reads the published messages
// itself. The field numbers are those of the official definitions:
// https://github.com/googleapis/googleapis/tree/master/google/cloud/universalledger/v1

const (
	maxID      = 60  // documented
	maxComment = 128 // documented
	maxUnits   = 10  // a bound of the simulator
	keyPEMP256 = 2   // KEY_FORMAT_PEM_EC_P256_SHA256
)

var errUnknownField = errors.New("a field that the simulator does not know")

// amount is a CurrencyValue message.
type amount int64

// decode reads a message into the places that field returns for its numbers. It
// refuses an unknown field: ignoring one would execute less than was signed.
func decode(data []byte, field func(uint64) any) error {
	return protowire.Each(data, func(e protowire.Element) error {
		text := e.Wire == 2
		switch to := field(e.Number).(type) {
		case *string:
			if *to = string(e.Data); text && utf8.Valid(e.Data) {
				return nil
			}
		case *[]string:
			if *to = append(*to, string(e.Data)); text && utf8.Valid(e.Data) {
				return nil
			}
		case *[]byte:
			if *to = e.Data; text {
				return nil
			}
		case *[][]byte:
			if *to = append(*to, e.Data); text {
				return nil
			}
		case *uint64:
			if *to = e.Value; e.Wire == 0 {
				return nil
			}
		case *int64:
			if *to = int64(e.Value); e.Wire == 0 {
				return nil
			}
		case *[]uint64:
			return e.Numbers(func(v uint64) error { *to = append(*to, v); return nil })
		case *amount:
			if text {
				return decode(e.Data, only((*int64)(to)))
			}
		case func([]byte) error:
			if text {
				return to(e.Data)
			}
		default:
			return errUnknownField
		}
		return protowire.ErrMalformed
	})
}

// only gives the places of a message whose fields are numbered from 1.
func only(places ...any) func(uint64) any {
	return func(number uint64) any {
		if number > uint64(len(places)) {
			return nil
		}
		return places[number-1]
	}
}

// body holds the fields of all transaction kinds. Each kind has some of them.
type body struct {
	key                                  []byte
	keyFormat, slot, status, mode        uint64
	comment, currency                    string
	account, manager, payer, beneficiary string
	tokenManager                         string // optional: the default one of the account manager
	roles                                []uint64
	amount                               amount
	round                                int64
}

// kind is a transaction kind: who may send it, its fields by number, and its effect.
type kind struct {
	sender string // the type of the sender's account, or empty for any
	fields func(*body) map[uint64]any
	run    func(*execution, *body) error
}

// kinds is indexed by the field number in ClientTransaction.
var kinds map[uint64]kind

func init() { // The table refers to methods that refer to the table.
	kinds = map[uint64]kind{
		13: {platformOperator, func(b *body) map[uint64]any {
			return map[uint64]any{1: &b.key, 3: &b.keyFormat, 2: &b.comment}
		}, (*execution).transferPlatformOperator},
		14: {platformOperator, func(b *body) map[uint64]any {
			return map[uint64]any{1: &b.key, 4: &b.keyFormat, 2: &b.comment, 5: &b.currency}
		}, (*execution).createCurrencyOperator},
		15: {platformOperator, func(b *body) map[uint64]any {
			return map[uint64]any{1: &b.key, 5: &b.keyFormat, 2: &b.comment, 6: &b.account}
		}, (*execution).transferCurrencyOperator},
		16: {currencyOperator, func(b *body) map[uint64]any {
			return map[uint64]any{1: &b.key, 6: &b.keyFormat, 4: &b.comment, 5: &b.mode}
		}, (*execution).createClearinghouse},
		17: {currencyOperator, func(b *body) map[uint64]any {
			return map[uint64]any{1: &b.key, 5: &b.keyFormat, 3: &b.tokenManager, 4: &b.comment}
		}, (*execution).createAccountManager},
		18: {currencyOperator, func(b *body) map[uint64]any {
			return map[uint64]any{1: &b.key, 5: &b.keyFormat, 4: &b.comment}
		}, (*execution).createTokenManager},
		19: {clearinghouse, func(b *body) map[uint64]any { return map[uint64]any{3: &b.account, 2: &b.amount} }, (*execution).increaseLimit},
		20: {clearinghouse, func(b *body) map[uint64]any { return map[uint64]any{3: &b.account, 2: &b.amount} }, (*execution).decreaseLimit},
		21: {clearinghouse, func(b *body) map[uint64]any {
			return map[uint64]any{6: &b.payer, 7: &b.beneficiary, 3: &b.amount, 5: &b.round}
		}, (*execution).settle},
		22: {tokenManager, func(b *body) map[uint64]any { return map[uint64]any{1: &b.amount, 3: &b.beneficiary} }, (*execution).mint},
		23: {tokenManager, func(b *body) map[uint64]any { return map[uint64]any{1: &b.amount, 3: &b.payer} }, (*execution).burn},
		24: {accountManager, func(b *body) map[uint64]any {
			return map[uint64]any{1: &b.key, 6: &b.keyFormat, 2: &b.roles, 3: &b.status, 4: &b.comment, 7: &b.tokenManager}
		}, (*execution).createAccount},
		25: {accountManager, func(b *body) map[uint64]any { return map[uint64]any{2: &b.account} }, (*execution).deactivate},
		26: {accountManager, func(b *body) map[uint64]any { return map[uint64]any{2: &b.account} }, (*execution).activate},
		27: {accountManager, func(b *body) map[uint64]any { return map[uint64]any{3: &b.account, 2: &b.roles} }, (*execution).addRoles},
		28: {accountManager, func(b *body) map[uint64]any { return map[uint64]any{3: &b.account, 2: &b.roles} }, (*execution).removeRoles},
		29: {accountManager, func(b *body) map[uint64]any { return map[uint64]any{3: &b.account, 4: &b.manager} }, (*execution).changeManager},
		30: {user, func(b *body) map[uint64]any { return map[uint64]any{4: &b.beneficiary, 2: &b.amount} }, (*execution).transfer},
		36: {"", func(b *body) map[uint64]any { return map[uint64]any{1: &b.slot} }, (*execution).removeKey},
		37: {"", func(b *body) map[uint64]any { return map[uint64]any{1: &b.slot, 2: &b.key, 3: &b.keyFormat} }, (*execution).replaceKey},
	}
}

// refused are the transaction kinds that the simulator does not run.
var refused = map[uint64]string{
	6:  "Operational transactions are not served: the simulator makes no network snapshots.",
	31: contracts, 32: contracts, 33: contracts, 34: contracts, 35: contracts,
}

const contracts = "Contracts are not served: the simulator does not run GCULpy code and has no contract token manager."

// transaction is a SignedTransaction with the ClientTransaction inside it.
type transaction struct {
	raw, client, signature []byte
	slot                   uint64
	others                 [][]byte
	otherSlots             []uint64

	sender      string
	signatories []string
	sequence    int64
	chained     uint64
	kind        kind
	body        body
	units       []*transaction // of a chain, which has no kind
}

// read decodes a transaction and checks all that does not depend on the ledger.
func read(raw []byte, chained bool) (*transaction, error) {
	t := &transaction{raw: raw}
	var network string
	var units [][]byte
	bodies := 0
	err := decode(raw, only(&t.client, nil, &t.signature, &t.others, &t.slot, &t.otherSlots))
	if err == nil {
		err = decode(t.client, func(number uint64) any {
			switch number {
			case 3:
				return &t.sequence
			case 7:
				return &t.chained
			case 9:
				return &network
			case 11:
				return &t.sender
			case 12:
				return &t.signatories
			}
			return func(data []byte) error {
				bodies++
				if number == 8 {
					return decode(data, only(&units))
				}
				if reason := refused[number]; reason != "" {
					return &fault{status: "UNIMPLEMENTED", message: reason}
				}
				var ok bool
				if t.kind, ok = kinds[number]; !ok {
					return errUnknownField
				}
				places := t.kind.fields(&t.body)
				if err := decode(data, func(n uint64) any { return places[n] }); err != nil {
					return err
				}
				return t.body.check(places)
			}
		})
	}
	var f *fault
	switch {
	case errors.As(err, &f):
		return nil, err
	case err != nil:
		return nil, invalid("The transaction is not a serialized SignedTransaction: %v.", err)
	case bodies != 1:
		return nil, invalid("A transaction must have exactly one kind.")
	case network != Network:
		return nil, invalid("The transaction is for the network %.60q, not %q.", network, Network)
	case (t.chained != 0) != chained:
		return nil, invalid("chained_unit must be true in the units of a chain and false elsewhere.")
	case chained && (t.sequence != 0 || t.kind.run == nil):
		return nil, invalid("A unit of a chain has no sequence number and is not a chain itself.")
	case t.kind.run == nil && (len(units) == 0 || len(units) > maxUnits):
		return nil, invalid("A chain must have 1 to %d units.", maxUnits)
	}
	for _, raw := range units {
		unit, err := read(raw, true)
		if err != nil {
			return nil, err
		}
		t.units = append(t.units, unit)
	}
	return t, nil
}

var currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)

// check validates the fields that a kind has.
func (b *body) check(places map[uint64]any) error {
	has := map[any]bool{}
	for _, place := range places {
		has[place] = true
	}
	if has[&b.key] {
		if b.keyFormat != keyPEMP256 {
			return &fault{status: "UNIMPLEMENTED", message: "Only keys of the format KEY_FORMAT_PEM_EC_P256_SHA256 are served. Without a key_format, Google Cloud expects the deprecated Tink format."}
		}
		_, key, err := publicKey(b.key)
		if err != nil {
			return invalid("The public key is not valid: %v.", err)
		}
		b.key = key
	}
	for _, id := range []*string{&b.account, &b.manager, &b.payer, &b.beneficiary} {
		if has[id] && (*id == "" || len(*id) > maxID) {
			return invalid("Give the ID of every account that the transaction names, with at most %d characters.", maxID)
		}
	}
	for _, role := range b.roles {
		if role < 5 || role > 8 {
			return invalid("Unknown role %d.", role)
		}
	}
	switch {
	case len(b.tokenManager) > maxID:
		return invalid("An account ID has at most %d characters.", maxID)
	case utf8.RuneCountInString(b.comment) > maxComment:
		return invalid("A comment has at most %d characters.", maxComment)
	case has[&b.amount] && b.amount <= 0:
		return invalid("The amount must be positive.")
	case has[&b.currency] && !currencyCode.MatchString(b.currency):
		return invalid("currency_code must be a 3-capital-letter ISO 4217 code.")
	case has[&b.mode] && b.mode != modeDeferred && b.mode != modeInstant:
		return invalid("settlement_mode must be SETTLEMENT_MODE_DEFERRED or SETTLEMENT_MODE_INSTANT.")
	case has[&b.slot] && b.slot != 1 && b.slot != 2:
		return invalid("key_slot must be KEY_SLOT_PRIMARY or KEY_SLOT_ALTERNATE.")
	case has[&b.roles] && has[&b.account] && len(b.roles) == 0:
		return invalid("Give the roles to change.")
	case b.status > 2:
		return invalid("Unknown account status %d.", b.status)
	}
	slices.Sort(b.roles)
	b.roles = slices.Compact(b.roles)
	return nil
}

// publicKey reads a PEM public key of the P-256 curve, and returns the text of
// that key alone too. The PEM decoder skips anything around and in the block
// that is not the key, so the text must be the same as that one but for spaces.
func publicKey(text []byte) (*ecdsa.PublicKey, []byte, error) {
	if len(text) > maxKey {
		return nil, nil, fmt.Errorf("it has more than %d bytes", maxKey)
	}
	block, _ := pem.Decode(text)
	if block == nil || block.Type != "PUBLIC KEY" {
		return nil, nil, errors.New("it must be one PEM block of the type PUBLIC KEY")
	}
	alone := pem.EncodeToMemory(&pem.Block{Type: block.Type, Bytes: block.Bytes})
	if !bytes.Equal(bytes.Join(bytes.Fields(text), nil), bytes.Join(bytes.Fields(alone), nil)) {
		return nil, nil, errors.New("it must be one PEM block without headers or other text")
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, nil, errors.New("it holds no public key")
	}
	key, ok := parsed.(*ecdsa.PublicKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, nil, errors.New("it must be an elliptic curve key of the P-256 curve")
	}
	return key, alone, nil
}

// signedBy checks a DER signature over the SHA-256 digest of a message.
func signedBy(keyPEM, message, signature []byte) bool {
	key, _, err := publicKey(keyPEM)
	digest := sha256.Sum256(message)
	return err == nil && ecdsa.VerifyASN1(key, digest[:], signature)
}

// signedMessage is what the sender and the other signatories sign: the client
// transaction, or for a chain the digests of it and of each signed unit.
func (t *transaction) signedMessage() []byte {
	if t.kind.run != nil {
		return t.client
	}
	sum := sha256.Sum256(t.client)
	message := sum[:]
	for _, unit := range t.units {
		sum := sha256.Sum256(unit.raw)
		message = append(message, sum[:]...)
	}
	return message
}
