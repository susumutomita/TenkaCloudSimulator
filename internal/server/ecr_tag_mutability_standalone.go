package server

import (
	"net"
	"net/http"
	"net/netip"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

const ecrTagMutabilityProfile = "conditional-v1"

// NewAuthenticatedStandaloneOnListener adds optional console profiles to an
// ordinary direct standalone server. The standalone launcher must pass the
// actual TCP listener's Addr after binding and serve this handler directly
// through NewAccess with allowRemote=false; this constructor does not itself
// authenticate. Existing embedding and alternate-runtime constructors stay dark.
func NewAuthenticatedStandaloneOnListener(path string, options ProviderConfig, bound net.Addr) (http.Handler, func() error, error) {
	return newWithProviderProfile(path, options, nil, standaloneECRListener(options, bound))
}

func standaloneECRListener(options ProviderConfig, bound net.Addr) netip.AddrPort {
	if options.ownedPostgres != nil || options.configureInstances != nil || options.closeInstances != nil ||
		options.battleCapabilities != nil || options.terminalSessions != nil || options.commandAPI != nil ||
		options.instanceStackLaunchConfigured != nil {
		return netip.AddrPort{}
	}
	tcp, ok := bound.(*net.TCPAddr)
	if !ok || tcp == nil || tcp.Port < 1 || tcp.Port > 65535 {
		return netip.AddrPort{}
	}
	addr := tcp.AddrPort()
	if !ecrTagMutabilityListenerSupported(addr) {
		return netip.AddrPort{}
	}
	return addr
}

func standaloneECRSettings(engine *catalog.Engine, listener netip.AddrPort) *ecrTagMutabilityHTTP {
	if !ecrTagMutabilityListenerSupported(listener) {
		return nil
	}
	// This optional presentation must not disable the native provider if
	// the required same-Engine storage or IAM binding is unavailable.
	editor, err := engine.NewECRTagMutabilityEditor()
	if err != nil {
		return nil
	}
	handler, err := newECRTagMutabilityHTTP(editor, listener)
	if err != nil {
		return nil
	}
	return handler
}
