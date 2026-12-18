package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net"
	"path/filepath"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraidp"
)

// An existing service provider owns the signing key and the callback. This
// launcher starts just the IdP. No user pool or management API is provisioned.
func runEntraSAML(parent context.Context, args []string, output io.Writer) (result error) {
	flags := flag.NewFlagSet("entra-saml", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	dir := flags.String("fixture-dir", "", "new absolute directory inside a private directory")
	entity := flags.String("entity-id", "", "service provider entity ID")
	acs := flags.String("acs-url", "", "exact HTTPS loopback assertion consumer URL")
	certificate := flags.String("signing-certificate", "", "base64 DER public SP request-signing certificate")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			flags.SetOutput(output)
			flags.Usage()
			return nil
		}
		return errors.New("invalid entra-saml arguments")
	}
	if flags.NArg() != 0 || !filepath.IsAbs(*dir) || filepath.Clean(*dir) != *dir || len(*certificate) > 5464 || *certificate == "" || *entity == "" || *acs == "" {
		return errors.New("entra-saml requires a new absolute fixture directory, an entity ID, an ACS and a public signing certificate")
	}
	der, err := base64.StdEncoding.Strict().DecodeString(*certificate)
	if err != nil || base64.StdEncoding.EncodeToString(der) != *certificate {
		return errors.New("expected a base64 DER public signing certificate")
	}
	if err := parent.Err(); err != nil {
		return err
	}
	root, cleanup, err := localSAMLSetupWorkspace(*dir)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, cleanup()) }()
	const lifetime = 10 * time.Minute
	ctx, cancel := context.WithTimeout(parent, lifetime)
	defer cancel()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return errors.New("could not bind local SAML identity provider")
	}
	socket := &localSSOListener{Listener: listener}
	defer func() { result = localSSOJoinCleanup(result, socket.close(), errLocalSSOCloseListener) }()
	idp, code, err := entraidp.New(entraidp.Config{Origin: socket.origin(), IncludeName: true,
		ServiceProvider: entraidp.ServiceProvider{EntityID: *entity, ACS: *acs, SigningCertificateDER: der}})
	if err != nil {
		return err
	}
	defer idp.Close()
	ca, _, leaves, err := localSSOTLSFor(1, time.Now(), lifetime+time.Minute)
	if err != nil {
		return errors.New("could not create isolated SAML TLS material")
	}
	if err = localSAMLSetupWrite(root, "local-ca.pem", ca); err != nil {
		return err
	}
	if err = localSAMLSetupWrite(root, "login-code", []byte(code+"\n")); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	socket.serve(idp, leaves[0])
	public := idp.Public()
	if err = json.NewEncoder(output).Encode(map[string]string{
		"entraMetadataUrl": public.MetadataURL, "signInUrl": public.SSOURL,
		"subject": public.ObjectID, "email": public.Email(),
	}); err != nil {
		return errors.New("could not publish local identity provider addresses")
	}
	select {
	case <-ctx.Done():
		return nil
	case <-socket.done:
		socket.serveFinished = true
		return errors.New("local identity provider stopped")
	}
}
