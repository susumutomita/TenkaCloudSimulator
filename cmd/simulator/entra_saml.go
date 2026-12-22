package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net"
	"os"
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
	deferred := flags.Bool("wait-for-sp", false, "serve metadata, then enroll once from a new private <fixture-dir>.sp.json")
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
	if flags.NArg() != 0 || !filepath.IsAbs(*dir) || filepath.Clean(*dir) != *dir || len(*certificate) > 5464 || (*deferred && (*certificate != "" || *entity != "" || *acs != "")) || (!*deferred && (*certificate == "" || *entity == "" || *acs == "")) {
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
	if !*deferred {
		sp := entraidp.ServiceProvider{EntityID: *entity, ACS: *acs, SigningCertificateDER: der}
		return serveEntraSAML(parent, root, output, sp, nil)
	}
	registrations, err := openLocalSAMLSetupPrivateDir(filepath.Dir(*dir))
	if err != nil {
		return err
	}
	defer registrations.Close()
	return serveEntraSAML(parent, root, output, entraidp.ServiceProvider{}, &samlEnrollment{root: registrations, file: filepath.Base(*dir) + ".sp.json"})
}

type samlEnrollment struct {
	root      *os.Root
	file      string
	access    entraidp.DirectoryAccess
	principal string
}

// Both entry points use the same pinned SP enrollment and private code publisher.
func serveEntraSAML(parent context.Context, root *os.Root, output io.Writer, sp entraidp.ServiceProvider, registration *samlEnrollment) (result error) {
	lifetime := 10 * time.Minute
	if registration != nil {
		lifetime = entraidp.InteractiveLifetime
		if _, err := registration.root.Lstat(registration.file); !errors.Is(err, os.ErrNotExist) {
			return errors.New("registration file must be new")
		}
	}
	ctx, cancel := context.WithTimeout(parent, lifetime)
	defer cancel()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return errors.New("could not bind local SAML identity provider")
	}
	socket := &localSSOListener{Listener: listener}
	defer func() { result = localSSOJoinCleanup(result, socket.close(), errLocalSSOCloseListener) }()
	var idp *entraidp.Fixture
	var enroll func(entraidp.ServiceProvider) error
	var code string
	if registration != nil && registration.access != nil {
		idp, enroll, err = entraidp.PrepareDirectoryInteractive(socket.origin(), localSAMLCodePublisher(root), registration.access)
	} else if registration != nil {
		idp, enroll, err = entraidp.PrepareInteractive(socket.origin(), localSAMLCodePublisher(root))
	} else {
		idp, code, err = entraidp.New(entraidp.Config{Origin: socket.origin(), IncludeName: true, ServiceProvider: sp})
	}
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
	if registration == nil {
		if err = localSAMLSetupWrite(root, "login-code", []byte(code+"\n")); err != nil {
			return err
		}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	socket.serve(idp, leaves[0])
	public := idp.Public()
	record := map[string]string{
		"entraMetadataUrl": public.MetadataURL, "signInUrl": public.SSOURL,
		"subject": public.ObjectID, "email": public.Email(),
	}
	if registration != nil {
		if registration.access != nil {
			record["tenantId"] = public.TenantID
			record["principalId"] = registration.principal
		}
		record["tlsPin"], err = browserPin(leaves[0].Certificate[0])
		if err != nil {
			return err
		}
	}
	if err = json.NewEncoder(output).Encode(record); err != nil {
		return errors.New("could not publish local identity provider addresses")
	}
	if registration != nil {
		if err := awaitSP(ctx, registration.root, registration.file, socket, enroll); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if err := json.NewEncoder(output).Encode(map[string]bool{"registered": true}); err != nil {
			return errors.New("could not confirm registration")
		}
	}
	select {
	case <-ctx.Done():
		return nil
	case <-socket.done:
		socket.serveFinished = true
		return errors.New("local identity provider stopped")
	}
}

// The launcher writes a complete public registration by atomic rename. No HTTP
// request, metadata lookup or first sign-in can supply a trusted signing key.
func awaitSP(ctx context.Context, root *os.Root, name string, socket *localSSOListener, enroll func(entraidp.ServiceProvider) error) error {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-socket.done:
			socket.serveFinished = true
			return errors.New("identity provider stopped before registration")
		case <-ticker.C:
			info, err := root.Lstat(name)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			invalid := errors.New("invalid private service provider registration")
			if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 8192 {
				return invalid
			}
			f, err := root.Open(name)
			if err != nil {
				return invalid
			}
			defer f.Close()
			current, err := f.Stat()
			if err != nil || !os.SameFile(info, current) || current.Size() != info.Size() {
				return invalid
			}
			dec := json.NewDecoder(io.LimitReader(f, 8193))
			dec.DisallowUnknownFields()
			var sp entraidp.ServiceProvider
			if dec.Decode(&sp) != nil || dec.Decode(new(any)) != io.EOF {
				return invalid
			}
			return enroll(sp)
		}
	}
}
