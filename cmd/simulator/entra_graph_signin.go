package main

import (
	"encoding/json"
	"path/filepath"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entragraph"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraidp"
)

const (
	signInRecordFile = "saml.json"
	memberFile       = "member.json"

	directorySignInUsage = "entra-graph serve --directory NEW_PRIVATE_PATH --saml-applications [--local-reply https://PUBLIC_HOST=https://127.0.0.1[:PORT][/PATH]]\n" +
		"Every enterprise application that Graph configures can sign in at the directory's own address. The addresses are in NEW_PRIVATE_PATH/saml.json.\n"
)

// directorySignIn adds the SAML issuer of every enterprise application to the
// listener of the directory.
type directorySignIn struct {
	replies []entraidp.LocalReply
	tenant  *entraidp.Tenant
}

// signInRecord is what a startup script needs. It holds no secret.
type signInRecord struct {
	TenantID      string `json:"tenantId"`
	Subject       string `json:"subject"`
	Email         string `json:"email"`
	Issuer        string `json:"issuer"`
	SignInURL     string `json:"signInUrl"`
	MetadataURL   string `json:"metadataUrl"`
	TLSPin        string `json:"tlsPin"`
	LoginCodeFile string `json:"loginCodeFile"`
	MemberFile    string `json:"memberFile"`
}

func (s *directorySignIn) start(files *runFiles, dir, origin string, d *entragraph.Directory, leaf []byte, until time.Time) ([]byte, error) {
	pin, err := browserPin(leaf)
	if err != nil {
		return nil, err
	}
	s.tenant, err = entraidp.NewTenant(entraidp.TenantConfig{Applications: directoryApplications{d}, Origin: origin,
		LocalReplies: s.replies, Until: until, Publish: files.publishCode, CodeFile: filepath.Join(dir, signInCodeFile)})
	if err != nil {
		return nil, err
	}
	member, err := json.Marshal(s.tenant.Member())
	if err != nil {
		return nil, err
	}
	if err = files.write(memberFile, append(member, '\n')); err != nil {
		return nil, err
	}
	p := s.tenant.Public()
	line, err := json.Marshal(signInRecord{p.TenantID, p.ObjectID, p.Email(), p.Issuer, p.SignInURL, p.MetadataURL, pin, filepath.Join(dir, signInCodeFile), filepath.Join(dir, memberFile)})
	if err != nil {
		return nil, err
	}
	line = append(line, '\n')
	return line, files.write(signInRecordFile, line)
}

// directoryApplications lets the issuer read the directory's applications.
type directoryApplications struct{ *entragraph.Directory }

func (d directoryApplications) ByClient(appID string) (entraidp.Application, bool) {
	return issuerApplication(d.SAMLApplication(appID))
}

func (d directoryApplications) ByIdentifier(entityID string) (entraidp.Application, bool) {
	return issuerApplication(d.SAMLApplicationByIdentifier(entityID))
}

func issuerApplication(a entragraph.SAMLApplication, ok bool) (entraidp.Application, bool) {
	return entraidp.Application(a), ok
}
