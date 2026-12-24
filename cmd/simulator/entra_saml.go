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
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraidp"
)

// An existing service provider owns the signing key and the callback. This
// launcher starts just the IdP. No user pool or management API is provisioned.
func runEntraSAML(parent context.Context, args []string, output io.Writer) (result error) {
	defer reportBrokenPipes()()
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
	files, cleanup, err := localSAMLSetupWorkspace(*dir)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, cleanup()) }()
	if !*deferred {
		sp := entraidp.ServiceProvider{EntityID: *entity, ACS: *acs, SigningCertificateDER: der}
		return serveEntraSAML(parent, files, output, sp, nil)
	}
	registrations, err := openLocalSAMLSetupPrivateDir(filepath.Dir(*dir))
	if err != nil {
		return err
	}
	defer registrations.Close()
	return serveEntraSAML(parent, files, output, entraidp.ServiceProvider{}, &samlEnrollment{root: registrations, file: filepath.Base(*dir) + ".sp.json"})
}

type samlEnrollment struct {
	root      *os.Root
	file      string
	access    entraidp.DirectoryAccess
	principal string
}

// Both entry points use the same pinned SP enrollment and private code publisher.
func serveEntraSAML(parent context.Context, files *runFiles, output io.Writer, sp entraidp.ServiceProvider, registration *samlEnrollment) (result error) {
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
		idp, enroll, err = entraidp.PrepareDirectoryInteractive(socket.origin(), files.publishCode, registration.access)
	} else if user, ok := neighbourUser(registration); ok {
		idp, enroll, err = entraidp.PrepareInteractiveUser(socket.origin(), files.publishCode, user.TenantID, user.Subject)
	} else if registration != nil {
		idp, enroll, err = entraidp.PrepareInteractive(socket.origin(), files.publishCode)
	} else {
		idp, code, err = entraidp.New(entraidp.Config{Origin: socket.origin(), IncludeName: true, ServiceProvider: sp})
	}
	if err != nil {
		return err
	}
	defer idp.Close()
	idp.ShowCodeFile(filepath.Join(files.dir, signInCodeFile))
	ca, _, leaves, err := localSSOTLSFor(1, time.Now(), lifetime+time.Minute)
	if err != nil {
		return errors.New("could not create isolated SAML TLS material")
	}
	if err = files.write("local-ca.pem", ca); err != nil {
		return err
	}
	if registration == nil {
		if err = files.write(signInCodeFile, []byte(code+"\n")); err != nil {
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
		if err == nil {
			err = files.write(aws.BrowserPinFile, []byte(record["tlsPin"]+"\n"))
		}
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
			return enroll(throughSignIn(root, sp))
		}
	}
}

// throughSignIn changes a service provider whose addresses are those of an AWS
// Emulator. If the SDK directory of a simulator next to this fixture completes
// the sign-ins of that emulator, the assertion must go there.
func throughSignIn(root *os.Root, sp entraidp.ServiceProvider) entraidp.ServiceProvider {
	for _, name := range neighbours(root) {
		emulator, signIn := readLine(root, filepath.Join(name, signInForFile)), readLine(root, filepath.Join(name, signInFile))
		path, ok := strings.CutPrefix(sp.ACS, emulator+"/")
		logout, both := strings.CutPrefix(sp.LogoutACS, emulator+"/")
		if emulator == "" || signIn == "" || !ok || sp.LogoutACS != "" && !both {
			continue
		}
		sp.ACS = signIn + "/" + path
		if both {
			sp.LogoutACS = signIn + "/" + logout
		}
		return sp
	}
	return sp
}

// besideSimulator reports whether a simulator that completes an AWS Emulator by
// its own choices has its SDK directory in root.
func besideSimulator(root *os.Root) bool {
	return slices.ContainsFunc(neighbours(root), func(name string) bool { return readLine(root, filepath.Join(name, companionFile)) != "" })
}

// neighbourUser is the user of the local directory in the same private
// directory, if its applications can sign that user in.
func neighbourUser(registration *samlEnrollment) (user signInRecord, ok bool) {
	if registration == nil {
		return user, false
	}
	for _, name := range neighbours(registration.root) {
		if json.Unmarshal([]byte(readLine(registration.root, filepath.Join(name, signInRecordFile))), &user) == nil && graphRegisterID.MatchString(user.TenantID) && graphRegisterID.MatchString(user.Subject) {
			return user, true
		}
	}
	return user, false
}

// neighbours returns the names of the directories in root.
func neighbours(root *os.Root) (names []string) {
	directory, err := root.Open(".")
	if err != nil {
		return nil
	}
	defer directory.Close()
	entries, _ := directory.ReadDir(256)
	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	slices.Sort(names)
	return names
}

// readLine returns the text of a small file, or nothing.
func readLine(root *os.Root, name string) string {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return ""
	}
	data, err := root.ReadFile(name)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}
