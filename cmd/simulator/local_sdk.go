package main

import (
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	mathrand "math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
)

func writePrivate(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err := errors.Join(err, f.Close()); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}

// apartFrom and apartTo limit ports that no system gives to a program by itself.
const apartFrom, apartTo = 20000, 30000

// listenApart opens the listener. An AWS Emulator in a container has ports of
// its own: it gives each function URL one of them, and takes every request with
// the Host 127.0.0.1:<that port> as one for this function. A request that a role
// has signed reaches the emulator with the Host of this listener, so a port that
// the operator leaves open must not be one that a function can get.
func listenApart(address string, emulator bool) (net.Listener, error) {
	if host, port, err := net.SplitHostPort(address); err == nil && port == "0" && emulator {
		for range 100 {
			port := strconv.Itoa(apartFrom + mathrand.IntN(apartTo-apartFrom))
			if l, err := net.Listen("tcp", net.JoinHostPort(host, port)); err == nil {
				return l, nil
			}
		}
	}
	return net.Listen("tcp", address)
}

// The SSM service key and operator identity have independent lifetimes.
func loadSSMKey(path, token, state string) ([]byte, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	for _, other := range []string{token, state} {
		name, err := filepath.Abs(other)
		if err != nil || abs == name {
			return nil, errors.New("use a dedicated SSM key file")
		}
	}
	const prefix = "TCSIM-SSM-KEY-1\x00"
	const size = len(prefix) + 32
	info, err := os.Lstat(abs)
	if errors.Is(err, os.ErrNotExist) {
		data := make([]byte, size)
		copy(data, prefix)
		_, _ = rand.Read(data[len(prefix):])
		if err := writePrivate(abs, data); err != nil {
			return nil, err
		}
		return data[len(prefix):], nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() != int64(size) {
		return nil, errors.New("SSM key must be a private regular simulator key file")
	}
	data, err := os.ReadFile(abs)
	if err != nil || len(data) != size || string(data[:len(prefix)]) != prefix {
		return nil, errors.New("invalid SSM key file")
	}
	return data[len(prefix):], nil
}

// Files are scoped to this listener. Publish the endpoint only after the
// CA and default SDK profile are complete. Never replace existing files.
func localSDKListener(l net.Listener, dir, token string, routes *aws.ServiceRoutes) (net.Listener, func() error, error) {
	if !regexp.MustCompile(`^[a-zA-Z0-9_-]{32,256}$`).MatchString(token) {
		return nil, nil, errors.New("SDK profile requires a URL-safe operator token")
	}
	ca, _, leaves, err := localSSOTLSFor(2, time.Now(), 24*time.Hour)
	if err != nil {
		return nil, nil, err
	}
	if err = os.Mkdir(dir, 0700); err != nil {
		return nil, nil, err
	}
	stopBrowser, err := startBrowserEndpoints(dir, routes, ca, leaves[1])
	if err != nil {
		return nil, nil, errors.Join(err, os.Remove(dir))
	}
	stopViewers := routes.StartCloudFrontViewers(leaves[1])
	stopAddresses := routes.ServeEmulatorAddresses(leaves[1])
	var files []string
	cleanup := func() error {
		stopViewers()
		stopAddresses()
		failure := stopBrowser()
		for i := len(files) - 1; i >= 0; i-- {
			if e := os.Remove(files[i]); e != nil && !errors.Is(e, os.ErrNotExist) {
				failure = errors.Join(failure, e)
			}
		}
		return errors.Join(failure, os.Remove(dir))
	}
	endpoint := "https://" + l.Addr().String()
	for _, entry := range []struct {
		name string
		data []byte
	}{
		{"ca.pem", ca},
		{"emulator_credentials", []byte("[default]\naws_access_key_id = TCSIMOPERATOR\naws_secret_access_key = " + token + "\n")},
		{"config", []byte(fmt.Sprintf("[default]\nregion = us-east-1\nendpoint_url = %s\nrequest_checksum_calculation = when_required\ns3 =\n    addressing_style = path\n    payload_signing_enabled = true\n", endpoint))},
		{"endpoint", []byte(endpoint + "\n")},
	} {
		file := filepath.Join(dir, entry.name)
		if err := writePrivate(file, entry.data); err != nil {
			return nil, nil, errors.Join(err, cleanup())
		}
		files = append(files, file)
	}
	return tls.NewListener(l, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: leaves[:1]}), cleanup, nil
}
