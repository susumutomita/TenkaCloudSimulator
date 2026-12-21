package entraidp

import (
	"crypto/rand"
	"fmt"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraclaims"
)

// Directory is one disposable Azure-shaped tenant and synthetic account. These
// identities do not authorize any Simulator, Graph or ARM operation.
type Directory struct {
	TenantID string
	ObjectID string
	email    string
}

// Email is the immutable, non-deliverable address of the generated account.
// It is available to the trusted fixture launcher, not a public metadata field.
func (d Directory) Email() string { return d.email }

func syntheticEmail(tenant, object string) (string, error) {
	return entraclaims.SyntheticEmail(tenant, object)
}

func newDirectory() (Directory, error) {
	d := Directory{TenantID: newGUID(), ObjectID: newGUID()}
	var err error
	d.email, err = syntheticEmail(d.TenantID, d.ObjectID)
	return d, err
}

func newGUID() string {
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}
