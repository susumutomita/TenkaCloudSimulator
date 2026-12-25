package universalledger

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
)

// The types of an account.
const (
	platformOperator = "platform operator"
	currencyOperator = "currency operator"
	clearinghouse    = "clearinghouse"
	accountManager   = "account manager"
	tokenManager     = "token manager"
	user             = "user account"
)

const (
	modeDeferred = 1
	modeInstant  = 2
	rolePayer    = 5
	roleReceiver = 6

	// Bounds of one ledger. Every version of an account is kept, because a
	// query may ask for the state of an earlier round.
	maxAccounts      = 1000
	maxTransactions  = 5000
	maxTokenManagers = 10 // of one currency; it bounds the pairs that owe each other

	// genesisID is the account of the operator's key. All other IDs are derived
	// from the transaction that creates the account.
	genesisID = "platform-operator"
)

const schema = `
CREATE TABLE IF NOT EXISTS gcp_ledger_networks(project TEXT PRIMARY KEY, operator_key BLOB NOT NULL, round INTEGER NOT NULL, accounts INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS gcp_ledger_accounts(project TEXT NOT NULL REFERENCES gcp_ledger_networks(project), id TEXT NOT NULL, round INTEGER NOT NULL, document BLOB NOT NULL, PRIMARY KEY(project,id,round));
CREATE TABLE IF NOT EXISTS gcp_ledger_keys(project TEXT NOT NULL REFERENCES gcp_ledger_networks(project), id TEXT NOT NULL, pem BLOB NOT NULL, PRIMARY KEY(project,id));
CREATE TABLE IF NOT EXISTS gcp_ledger_transactions(project TEXT NOT NULL REFERENCES gcp_ledger_networks(project), digest TEXT NOT NULL, document BLOB NOT NULL, PRIMARY KEY(project,digest));`

// account is one version of an account, or of a currency. A currency outlives
// its operators, so it has its own row, named after its first operator.
type account struct {
	Kind         string    `json:"kind"`
	Sequence     int64     `json:"sequence,omitempty"`
	Keys         [2]string `json:"keys"` // IDs of the primary and alternate key, or empty
	Comment      string    `json:"comment,omitempty"`
	Inactive     bool      `json:"inactive,omitempty"`
	Previous     string    `json:"previous,omitempty"` // the operator that this one replaced
	Creator      string    `json:"creator,omitempty"`  // for a user, the present account manager
	Currency     string    `json:"currency,omitempty"` // the row of the currency
	TokenManager string    `json:"tokenManager,omitempty"`
	Roles        []uint64  `json:"roles,omitempty"`
	Balance      int64     `json:"balance,omitempty"`
	Issued       int64     `json:"issued,omitempty"`
	Limit        int64     `json:"limit,omitempty"`
	Accounts     int       `json:"accounts,omitempty"` // that an account manager created
	Mode         uint64    `json:"mode,omitempty"`
	Debts        []debt    `json:"debts,omitempty"` // that a clearinghouse tracks

	// Of a currency.
	Code          string `json:"code,omitempty"`
	Operator      string `json:"operator,omitempty"`
	Clearinghouse string `json:"clearinghouse,omitempty"`
	TokenManagers int    `json:"tokenManagers,omitempty"`
}

type debt struct {
	Payer    string `json:"payer"`
	Receiver string `json:"receiver"`
	Amount   int64  `json:"amount"`
}

// record is a finalized transaction.
type record struct {
	Round   int64    `json:"round"`
	Time    string   `json:"time"`
	Status  string   `json:"status"`
	Message string   `json:"message,omitempty"`
	Outputs []string `json:"outputs,omitempty"` // IDs of created accounts
}

// execution runs one transaction. What it changes is visible to later units of
// the same transaction, and is stored only when all of them have succeeded.
type execution struct {
	tx              *sql.Tx
	project, digest string
	round           int64
	accounts        int
	loaded          map[string]*account
	stored          map[string][]byte
	keys            map[string][]byte // new ones
	outputs         []string

	// The unit that runs now.
	unit   *transaction
	sender *account
}

func begin(tx *sql.Tx, project, digest string) (*execution, error) {
	x := &execution{tx: tx, project: project, digest: digest, loaded: map[string]*account{}, stored: map[string][]byte{}, keys: map[string][]byte{}}
	err := tx.QueryRow("SELECT round,accounts FROM gcp_ledger_networks WHERE project=?", project).Scan(&x.round, &x.accounts)
	x.round++
	return x, err
}

// at reads the version of a row that was current in a round, or nil.
func at(tx *sql.Tx, project, id string, round int64) (*account, []byte, error) {
	var document []byte
	err := tx.QueryRow("SELECT document FROM gcp_ledger_accounts WHERE project=? AND id=? AND round<=? ORDER BY round DESC LIMIT 1", project, id, round).Scan(&document)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	a := new(account)
	if err == nil {
		err = json.Unmarshal(document, a)
	}
	return a, document, err
}

func (x *execution) load(id string) (*account, error) {
	if a := x.loaded[id]; a != nil {
		return a, nil
	}
	a, document, err := at(x.tx, x.project, id, x.round)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, &fault{status: "NOT_FOUND", message: "The account " + strconv.QuoteToASCII(id) + " does not exist."}
	}
	x.loaded[id], x.stored[id] = a, document
	return a, nil
}

// find reads an account of a type, and of the sender's currency if both have one.
func (x *execution) find(id, kind string) (*account, error) {
	if strings.Contains(id, "/") { // the row of a currency
		return nil, &fault{status: "NOT_FOUND", message: "The account " + strconv.QuoteToASCII(id) + " does not exist."}
	}
	a, err := x.load(id)
	switch {
	case err != nil:
		return nil, err
	case kind != "" && a.Kind != kind:
		return nil, failed("The account " + id + " is not a " + kind + ".")
	case x.sender != nil && x.sender.Currency != "" && a.Currency != "" && a.Currency != x.sender.Currency:
		return nil, failed("The account " + id + " belongs to another currency.")
	}
	return a, nil
}

// keyID names a key by its digest. An account has many versions, which would
// otherwise all repeat its keys.
func keyID(key []byte) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])
}

func (x *execution) keep(key []byte) string {
	id := keyID(key)
	x.keys[id] = key
	return id
}

// key returns the PEM text of a key, or nothing for an empty slot.
func (x *execution) key(id string) ([]byte, error) {
	if key := x.keys[id]; id == "" || key != nil {
		return key, nil
	}
	var key []byte
	err := x.tx.QueryRow("SELECT pem FROM gcp_ledger_keys WHERE project=? AND id=?", x.project, id).Scan(&key)
	return key, err
}

func (x *execution) save() error {
	for id, key := range x.keys {
		if _, err := x.tx.Exec("INSERT INTO gcp_ledger_keys(project,id,pem) VALUES(?,?,?) ON CONFLICT DO NOTHING", x.project, id, key); err != nil {
			return err
		}
	}
	for id, a := range x.loaded {
		document, err := json.Marshal(a)
		if err != nil {
			return err
		}
		if bytes.Equal(document, x.stored[id]) {
			continue
		}
		if _, err = x.tx.Exec("INSERT INTO gcp_ledger_accounts(project,id,round,document) VALUES(?,?,?,?)", x.project, id, x.round, document); err != nil {
			return err
		}
	}
	_, err := x.tx.Exec("UPDATE gcp_ledger_networks SET round=?,accounts=? WHERE project=?", x.round, x.accounts, x.project)
	return err
}

// submit checks a serialized SignedTransaction, runs it in a round of its own
// and returns its digest. A digest that the ledger knows is not run again.
func submit(tx *sql.Tx, project string, raw []byte, now string) (string, error) {
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	if known, err := transactionOf(tx, project, digest); err != nil || known != nil {
		return digest, err
	}
	t, err := read(raw, false)
	if err != nil {
		return "", err
	}
	x, err := begin(tx, project, digest)
	if err != nil {
		return "", err
	}
	if err = x.verify(t); err != nil {
		return "", err
	}
	if next := x.loaded[t.sender].Sequence; t.sequence != next {
		return "", failed("The next sequence number of the sender is " + strconv.FormatInt(next, 10) + ".")
	}
	if x.round > maxTransactions+1 { // the first round is that of the operator's key
		return "", &fault{status: "RESOURCE_EXHAUSTED", message: "The local ledger keeps at most " + strconv.Itoa(maxTransactions) + " transactions."}
	}
	units := t.units
	if units == nil {
		units = []*transaction{t}
	}
	result := record{Round: x.round, Time: now, Status: "OK"}
	err = active(x.loaded[t.sender]) // of a chain too, whose units have senders of their own
	for i := 0; err == nil && i < len(units); i++ {
		if i > 0 { // An earlier unit may have replaced or removed the key.
			x.sender = nil // that of the earlier unit, which may have another currency
			err = x.verify(units[i])
		}
		if err == nil {
			err = x.run(units[i])
		}
	}
	var f *fault
	if errors.As(err, &f) { // It failed: start over, so that only the sequence number changes.
		result.Status, result.Message = f.status, f.message
		if x, err = begin(tx, project, digest); err == nil {
			_, err = x.load(t.sender)
		}
	}
	if err != nil {
		return "", err
	}
	x.loaded[t.sender].Sequence++
	if err = x.save(); err != nil {
		return "", err
	}
	result.Outputs = x.outputs
	document, err := json.Marshal(result)
	if err == nil {
		_, err = tx.Exec("INSERT INTO gcp_ledger_transactions(project,digest,document) VALUES(?,?,?)", project, digest, document)
	}
	return digest, err
}

func transactionOf(tx *sql.Tx, project, digest string) (*record, error) {
	var document []byte
	err := tx.QueryRow("SELECT document FROM gcp_ledger_transactions WHERE project=? AND digest=?", project, digest).Scan(&document)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	known := new(record)
	if err == nil {
		err = json.Unmarshal(document, known)
	}
	return known, err
}

// verify checks the signatures of a transaction and of its units.
func (x *execution) verify(t *transaction) error {
	signers := append([]string{t.sender}, t.signatories...)
	slots := append([]uint64{t.slot}, t.otherSlots...)
	if len(t.otherSlots) == 0 {
		slots = append(slots, make([]uint64, len(t.signatories))...)
	}
	signatures := append([][]byte{t.signature}, t.others...)
	if len(signatures) != len(signers) || len(slots) != len(signers) {
		return invalid("The other signatures and key slots must match other_signatory_ids in number.")
	}
	message := t.signedMessage()
	for i, id := range signers {
		if slices.Contains(signers[:i], id) {
			return invalid("The account %.60q signs twice.", id)
		}
		if err := x.checkSignature(id, slots[i], message, signatures[i]); err != nil {
			return err
		}
	}
	for _, unit := range t.units {
		if err := x.verify(unit); err != nil {
			return err
		}
		// The units are signed on their own as well. Without the consent to this
		// chain, its sender could reuse a unit that was signed for another one.
		for _, id := range append([]string{unit.sender}, unit.signatories...) {
			if !slices.Contains(signers, id) {
				return invalid("The account %.60q signs a unit, so it must sign the chain too.", id)
			}
		}
	}
	return nil
}

func (x *execution) checkSignature(id string, slot uint64, message, signature []byte) error {
	a, err := x.find(id, "")
	var f *fault
	switch {
	case errors.As(err, &f):
		return invalid("%s", f.message)
	case err != nil:
		return err
	case slot > 2:
		return invalid("Unknown key slot %d.", slot)
	}
	key, err := x.key(a.Keys[max(slot, 1)-1])
	if err == nil && !signedBy(key, message, signature) {
		err = invalid("The signature of the account %s does not match its key.", id)
	}
	return err
}

func (x *execution) run(unit *transaction) (err error) {
	x.unit, x.sender = unit, nil
	sender, err := x.find(unit.sender, "")
	if err != nil {
		return err
	}
	if err = active(sender); err != nil {
		return err
	}
	if unit.kind.sender != "" && sender.Kind != unit.kind.sender {
		return &fault{status: "PERMISSION_DENIED", message: "The sender must be a " + unit.kind.sender + "."}
	}
	x.sender = sender
	return unit.kind.run(x, &unit.body)
}

func active(sender *account) error {
	if sender.Inactive {
		return failed("The sender is not active.")
	}
	return nil
}

func failed(message string) error { return &fault{status: "FAILED_PRECONDITION", message: message} }

// create adds an account with an ID that only this transaction can give.
func (x *execution) create(a account, b *body) (string, error) {
	if x.accounts++; x.accounts > maxAccounts {
		return "", &fault{status: "RESOURCE_EXHAUSTED", message: "The local ledger holds at most " + strconv.Itoa(maxAccounts) + " accounts."}
	}
	sum := sha256.Sum256([]byte(x.digest + "/" + strconv.Itoa(len(x.outputs))))
	id := hex.EncodeToString(sum[:20])
	a.Keys[0], a.Comment = x.keep(b.key), b.comment
	x.loaded[id] = &a
	x.outputs = append(x.outputs, id)
	return id, nil
}

func (x *execution) transferPlatformOperator(b *body) error {
	x.sender.Inactive = true
	_, err := x.create(account{Kind: platformOperator, Previous: x.unit.sender}, b)
	return err
}

func (x *execution) createCurrencyOperator(b *body) error {
	id, err := x.create(account{Kind: currencyOperator, Creator: x.unit.sender}, b)
	if err != nil {
		return err
	}
	x.loaded[id].Currency = "currency/" + id
	x.loaded["currency/"+id] = &account{Kind: "currency", Code: b.currency, Operator: id}
	return nil
}

func (x *execution) transferCurrencyOperator(b *body) error {
	old, err := x.find(b.account, currencyOperator)
	if err != nil {
		return err
	}
	if old.Inactive {
		return failed("The currency operator is not active.")
	}
	currency, err := x.load(old.Currency)
	if err != nil {
		return err
	}
	old.Inactive = true
	currency.Operator, err = x.create(account{Kind: currencyOperator, Creator: x.unit.sender, Previous: b.account, Currency: old.Currency}, b)
	return err
}

func (x *execution) createClearinghouse(b *body) error {
	currency, err := x.load(x.sender.Currency)
	if err != nil {
		return err
	}
	if currency.Clearinghouse != "" {
		return &fault{status: "ALREADY_EXISTS", message: "The currency has a clearinghouse already."}
	}
	currency.Clearinghouse, err = x.create(account{Kind: clearinghouse, Creator: x.unit.sender, Currency: x.sender.Currency, Mode: b.mode}, b)
	return err
}

func (x *execution) createTokenManager(b *body) error {
	currency, err := x.load(x.sender.Currency)
	if err != nil {
		return err
	}
	if currency.TokenManagers++; currency.TokenManagers > maxTokenManagers {
		return &fault{status: "RESOURCE_EXHAUSTED", message: "The local ledger allows " + strconv.Itoa(maxTokenManagers) + " token managers for each currency operator."}
	}
	_, err = x.create(account{Kind: tokenManager, Creator: x.unit.sender, Currency: x.sender.Currency}, b)
	return err
}

func (x *execution) createAccountManager(b *body) error {
	if b.tokenManager != "" {
		if _, err := x.find(b.tokenManager, tokenManager); err != nil {
			return err
		}
	}
	_, err := x.create(account{Kind: accountManager, Creator: x.unit.sender, Currency: x.sender.Currency, TokenManager: b.tokenManager}, b)
	return err
}

func (x *execution) createAccount(b *body) error {
	manager := b.tokenManager
	if manager == "" {
		manager = x.sender.TokenManager
	}
	if manager == "" {
		return failed("The account manager has no default token manager, so the transaction must name one.")
	}
	if _, err := x.find(manager, tokenManager); err != nil {
		return err
	}
	x.sender.Accounts++
	_, err := x.create(account{Kind: user, Creator: x.unit.sender, Currency: x.sender.Currency, TokenManager: manager, Roles: b.roles, Inactive: b.status == 2}, b)
	return err
}

// managed finds a user account that the sender manages.
func (x *execution) managed(b *body) (*account, error) {
	a, err := x.find(b.account, user)
	if err == nil && a.Creator != x.unit.sender {
		err = &fault{status: "PERMISSION_DENIED", message: "The sender is not the account manager of this account."}
	}
	return a, err
}

func (x *execution) deactivate(b *body) error {
	a, err := x.managed(b)
	if err == nil {
		a.Inactive = true
	}
	return err
}

func (x *execution) activate(b *body) error {
	a, err := x.managed(b)
	if err == nil {
		a.Inactive = false
	}
	return err
}

func (x *execution) addRoles(b *body) error {
	a, err := x.managed(b)
	if err == nil {
		a.Roles = append(a.Roles, b.roles...)
		slices.Sort(a.Roles)
		a.Roles = slices.Compact(a.Roles)
	}
	return err
}

func (x *execution) removeRoles(b *body) error {
	a, err := x.managed(b)
	if err == nil {
		a.Roles = slices.DeleteFunc(a.Roles, func(held uint64) bool { return slices.Contains(b.roles, held) })
	}
	return err
}

func (x *execution) changeManager(b *body) error {
	a, err := x.managed(b)
	if err != nil {
		return err
	}
	if _, err = x.find(b.manager, accountManager); err != nil {
		return err
	}
	if err = x.consent(b.manager); err == nil {
		a.Creator = b.manager
	}
	return err
}

// consent requires that an account besides the sender has signed the unit.
func (x *execution) consent(id string) error {
	if !slices.Contains(x.unit.signatories, id) {
		return &fault{status: "PERMISSION_DENIED", message: "The account " + id + " must sign the transaction too."}
	}
	return nil
}

func (x *execution) increaseLimit(b *body) error {
	a, err := x.find(b.account, tokenManager)
	if err != nil {
		return err
	}
	return add(&a.Limit, b.amount)
}

func (x *execution) decreaseLimit(b *body) error {
	a, err := x.find(b.account, tokenManager)
	if err != nil {
		return err
	}
	if int64(b.amount) > a.Limit-a.Issued {
		return failed("The limit would fall below the tokens that are issued.")
	}
	a.Limit -= int64(b.amount)
	return nil
}

func (x *execution) mint(b *body) error {
	a, err := x.receiver(b.beneficiary)
	if err != nil {
		return err
	}
	if a.TokenManager != x.unit.sender {
		return failed("The beneficiary has another token manager.")
	}
	if int64(b.amount) > x.sender.Limit-x.sender.Issued {
		return failed("The issued tokens would exceed the issuance limit.")
	}
	x.sender.Issued += int64(b.amount)
	return add(&a.Balance, b.amount)
}

func (x *execution) burn(b *body) error {
	a, err := x.find(b.payer, user)
	if err != nil {
		return err
	}
	if err = x.consent(b.payer); err != nil {
		return err
	}
	if a.TokenManager != x.unit.sender {
		return failed("The payer has another token manager.")
	}
	if int64(b.amount) > x.sender.Issued {
		return failed("The sender has issued fewer tokens. Tokens of other token managers must be settled first.")
	}
	x.sender.Issued -= int64(b.amount)
	return pay(a, b.amount)
}

func (x *execution) transfer(b *body) error {
	to, err := x.receiver(b.beneficiary)
	if err != nil {
		return err
	}
	if err = pay(x.sender, b.amount); err != nil {
		return err
	}
	if err = add(&to.Balance, b.amount); err != nil || to.TokenManager == x.sender.TokenManager {
		return err
	}
	// The payer's token manager now owes the amount to that of the beneficiary.
	currency, err := x.load(x.sender.Currency)
	if err != nil {
		return err
	}
	house, err := x.load(currency.Clearinghouse)
	if err != nil {
		return err
	}
	if house.Mode == modeInstant {
		return x.moveReserve(x.sender.TokenManager, to.TokenManager, b.amount)
	}
	return house.owe(x.sender.TokenManager, to.TokenManager, b.amount)
}

func (x *execution) receiver(id string) (*account, error) {
	a, err := x.find(id, user)
	if err == nil && !slices.Contains(a.Roles, roleReceiver) {
		err = failed("The beneficiary does not have ROLE_RECEIVER.")
	}
	return a, err
}

// pay takes tokens from a user account.
func pay(from *account, value amount) error {
	switch {
	case from.Inactive:
		return failed("The payer is not active.")
	case !slices.Contains(from.Roles, rolePayer):
		return failed("The payer does not have ROLE_PAYER.")
	case from.Balance < int64(value):
		return failed("The balance of the payer is not sufficient.")
	}
	from.Balance -= int64(value)
	return nil
}

func add(to *int64, value amount) error {
	if *to > math.MaxInt64-int64(value) {
		return &fault{status: "OUT_OF_RANGE", message: "The amount would exceed the largest 64-bit number."}
	}
	*to += int64(value)
	return nil
}

// moveReserve moves issued tokens and the reserve funds behind them, which the
// issuance limit stands for, between two token managers.
func (x *execution) moveReserve(payer, beneficiary string, value amount) error {
	from, err := x.load(payer)
	if err != nil {
		return err
	}
	to, err := x.load(beneficiary)
	if err != nil {
		return err
	}
	if from.Issued < int64(value) {
		return failed("The payer has issued fewer tokens.")
	}
	from.Issued -= int64(value)
	from.Limit -= int64(value)
	if err = add(&to.Limit, value); err == nil {
		to.Issued += int64(value) // never above the limit
	}
	return err
}

// owe adds to what one token manager owes another. Two token managers have one
// net debt, in one direction.
func (house *account) owe(payer, receiver string, value amount) error {
	i := slices.IndexFunc(house.Debts, func(d debt) bool {
		return d.Payer == payer && d.Receiver == receiver || d.Payer == receiver && d.Receiver == payer
	})
	if i < 0 {
		house.Debts = append(house.Debts, debt{payer, receiver, int64(value)})
		return nil
	}
	d := &house.Debts[i]
	if d.Payer == payer {
		return add(&d.Amount, value)
	}
	if d.Amount -= int64(value); d.Amount < 0 {
		*d = debt{payer, receiver, -d.Amount}
	}
	if d.Amount == 0 {
		house.Debts = slices.Delete(house.Debts, i, i+1)
	}
	return nil
}

func (x *execution) settle(b *body) error {
	for _, id := range []string{b.payer, b.beneficiary} {
		if _, err := x.find(id, tokenManager); err != nil {
			return err
		}
	}
	if b.round < 1 || b.round >= x.round {
		return failed("round_id must be an executed round.")
	}
	if !slices.ContainsFunc(x.sender.Debts, func(d debt) bool {
		return d.Payer == b.payer && d.Receiver == b.beneficiary && d.Amount >= int64(b.amount)
	}) {
		return failed("The payer does not owe the beneficiary this amount.")
	}
	if err := x.sender.owe(b.beneficiary, b.payer, b.amount); err != nil {
		return err
	}
	return x.moveReserve(b.payer, b.beneficiary, b.amount)
}

// signingSlot is the slot of the key that signed the unit.
func (x *execution) signingSlot() uint64 { return max(x.unit.slot, 1) }

// removeKey never takes the last key: the one that has just verified the unit
// is in the other slot.
func (x *execution) removeKey(b *body) error {
	if b.slot == x.signingSlot() || x.sender.Keys[b.slot-1] == "" {
		return failed("The slot is empty or holds the key that signed the transaction.")
	}
	x.sender.Keys[b.slot-1] = ""
	return nil
}

func (x *execution) replaceKey(b *body) error {
	if b.slot == x.signingSlot() {
		return failed("The slot holds the key that signed the transaction. Sign with the key of the other slot.")
	}
	x.sender.Keys[b.slot-1] = x.keep(b.key)
	return nil
}
