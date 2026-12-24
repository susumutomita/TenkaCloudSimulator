package entraidp

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"strings"
	"time"
)

// Member is the user of a directory as a program knows them that signs in like
// a person: with the address, the password and an authenticator app.
type Member struct {
	Email      string `json:"email"`
	Password   string `json:"password"`
	TOTPSecret string `json:"totpSecret"` // RFC 4648 base32, without padding
}

// The fields of the sign-in forms. The names other than fieldCode are those of
// the pages at login.microsoftonline.com, which programs look for.
const (
	fieldCode     = "code"
	fieldAddress  = "loginfmt"
	fieldPassword = "passwd"
	fieldOneTime  = "otc"
)

// signInFields are the fields that a form of the directory can submit.
var signInFields = []string{fieldCode, fieldAddress, fieldPassword, fieldOneTime}

const totpPeriod = 30 // seconds

func newMember(email string) (Member, []byte) {
	secret := make([]byte, 20) // RFC 4226 recommends 160 bits.
	rand.Read(secret)
	return Member{Email: email, Password: randomOpaque(), TOTPSecret: base32.StdEncoding.EncodeToString(secret)}, secret
}

// oneTimePassword is the RFC 6238 value of one period, with SHA-1 and six digits.
func oneTimePassword(secret []byte, period int64) string {
	mac := hmac.New(sha1.New, secret)
	_ = binary.Write(mac, binary.BigEndian, period)
	sum := mac.Sum(nil)
	return fmt.Sprintf("%06d", binary.BigEndian.Uint32(sum[sum[len(sum)-1]&15:])&0x7fffffff%1_000_000)
}

// answers checks one field of a form that waits for step, and tells which field
// comes next. Without a next field the user is signed in.
func (t *Tenant) answers(flow *tenantFlow, field, value string, now time.Time) (next string, correct bool) {
	switch {
	case field == fieldCode && flow.step == "":
		return "", t.accepts(flow, value)
	case field == fieldAddress && flow.step == "":
		return fieldPassword, strings.EqualFold(value, t.member.Email)
	case field == fieldPassword && flow.step == fieldPassword:
		return fieldOneTime, subtle.ConstantTimeCompare([]byte(value), []byte(t.member.Password)) == 1
	case field == fieldOneTime && flow.step == fieldOneTime:
		// The clocks of the two sides can be a little apart, and a person needs
		// time to type: RFC 6238 permits the neighbouring periods.
		found := 0
		for period := now.Unix()/totpPeriod - 1; period <= now.Unix()/totpPeriod+1; period++ {
			found |= subtle.ConstantTimeCompare([]byte(value), []byte(oneTimePassword(t.secret, period)))
		}
		return "", found == 1
	}
	return "", false
}
