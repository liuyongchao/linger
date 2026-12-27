package artifact

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/netguard"
)

func TestValidatePublicHTTPSHostRejectsNonPublicAndObfuscatedHosts(t *testing.T) {
	allowed := []string{
		"releases.heylinger.com",
		"registry.npmmirror.com.",
		"1.1.1.1",
		"2606:4700:4700::1111",
	}
	for _, host := range allowed {
		if err := validatePublicHTTPSHost(host); err != nil {
			t.Errorf("validatePublicHTTPSHost(%q) unexpected error: %v", host, err)
		}
	}

	rejected := []string{
		"",
		"localhost",
		"intranet",
		"service.local",
		"host.internal",
		"printer.lan",
		"metadata.google.internal",
		"127.0.0.1",
		"::1",
		"10.0.0.1",
		"172.16.0.1",
		"192.168.1.1",
		"100.64.0.1",
		"169.254.169.254",
		"198.18.1.1",
		"198.19.255.254",
		"fd00:ec2::254",
		"::ffff:127.0.0.1",
		"::ffff:198.18.1.1",
		"127.1",
		"198.18.1",
		"0177.0.0.1",
		"0x7f.0.0.1",
		"169.254.43518",
	}
	for _, host := range rejected {
		if err := validatePublicHTTPSHost(host); err == nil {
			t.Errorf("validatePublicHTTPSHost(%q) expected error, got nil", host)
		}
	}
	if err := ValidatePublicHTTPSURL("https://198.18.1.1/manifest.json"); err == nil {
		t.Error("ValidatePublicHTTPSURL(\"https://198.18.1.1/manifest.json\") expected error, got nil")
	}
}

func TestNewHTTPClientCheckRedirectPolicy(t *testing.T) {
	client := NewHTTPClient(nil)
	makeReq := func(raw string) *http.Request {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse url %q: %v", raw, err)
		}
		return &http.Request{URL: u}
	}

	if err := client.CheckRedirect(makeReq("https://releases.heylinger.com/a.tgz"), []*http.Request{makeReq("https://releases.heylinger.com/start")}); err != nil {
		t.Fatalf("expected valid public HTTPS redirect to pass, got %v", err)
	}
	if err := client.CheckRedirect(makeReq("http://releases.heylinger.com/a.tgz"), nil); err == nil {
		t.Fatal("expected HTTP redirect downgrade to be rejected")
	}
	if err := client.CheckRedirect(makeReq("https://user:pass@releases.heylinger.com/a.tgz"), nil); err == nil {
		t.Fatal("expected redirect with embedded credentials to be rejected")
	}
	for _, badTarget := range []string{
		"https://127.0.0.1/a.tgz",
		"https://169.254.169.254/latest/meta-data/",
		"https://198.18.1.1/manifest.json",
		"https://internal.local/a.tgz",
		"https://0x7f.0.0.1/a.tgz",
	} {
		if err := client.CheckRedirect(makeReq(badTarget), nil); err == nil {
			t.Errorf("expected redirect to %q to be rejected", badTarget)
		}
	}
	tooMany := make([]*http.Request, maxRedirects)
	for i := range tooMany {
		tooMany[i] = makeReq("https://releases.heylinger.com/hop")
	}
	if err := client.CheckRedirect(makeReq("https://releases.heylinger.com/final"), tooMany); err == nil {
		t.Fatal("expected redirect hop limit to reject 6th hop")
	}
}

func TestProxySelectionAndHostCollection(t *testing.T) {
	env := map[string]string{
		"https_proxy": "http://proxy.corp.example:8443",
		"http_proxy":  "proxy-http.corp.example:8080",
		"no_proxy":    "direct.example.com",
	}
	hosts := collectConfiguredProxyHosts(env)
	if _, ok := hosts["proxy.corp.example"]; !ok {
		t.Fatalf("expected proxy.corp.example in proxy hosts, got %v", hosts)
	}
	if _, ok := hosts["proxy-http.corp.example"]; !ok {
		t.Fatalf("expected proxy-http.corp.example in proxy hosts, got %v", hosts)
	}

	proxyFn := buildProxyFunc(env)
	proxiedReq, _ := http.NewRequest(http.MethodGet, "https://releases.heylinger.com/manifest.json", nil)
	proxyURL, err := proxyFn(proxiedReq)
	if err != nil || proxyURL == nil || proxyURL.Host != "proxy.corp.example:8443" {
		t.Fatalf("expected releases.heylinger.com to use https_proxy, got url=%v err=%v", proxyURL, err)
	}
	directReq, _ := http.NewRequest(http.MethodGet, "https://direct.example.com/manifest.json", nil)
	directProxy, err := proxyFn(directReq)
	if err != nil || directProxy != nil {
		t.Fatalf("expected NO_PROXY host to bypass proxy, got url=%v err=%v", directProxy, err)
	}
}

func TestNewHTTPClientDialContextRejectsNonPublicIPs(t *testing.T) {
	client := NewHTTPClient(nil)
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport.DialContext == nil {
		t.Fatal("expected *http.Transport with custom DialContext")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	for _, addr := range []string{
		"127.0.0.1:443",
		"169.254.169.254:443",
		"10.0.0.1:443",
		"198.18.1.1:443",
		"[::ffff:198.18.1.1]:443",
		"198.18.1:443",
		"[::1]:443",
		"localhost:443",
	} {
		conn, err := transport.DialContext(ctx, "tcp", addr)
		if conn != nil {
			_ = conn.Close()
		}
		if !errors.Is(err, netguard.ErrDisallowedIP) {
			t.Errorf("DialContext(%q) error = %v, want netguard.ErrDisallowedIP", addr, err)
		}
	}

	// Even when a user sets HTTPS_PROXY to cloud IMDS, netguard must block it.
	imdsClient := NewHTTPClient(map[string]string{"HTTPS_PROXY": "http://169.254.169.254:8080"})
	imdsTransport := imdsClient.Transport.(*http.Transport)
	conn, err := imdsTransport.DialContext(ctx, "tcp", "169.254.169.254:8080")
	if conn != nil {
		_ = conn.Close()
	}
	if !errors.Is(err, netguard.ErrDisallowedIP) {
		t.Fatalf("expected IMDS proxy dial to fail with netguard.ErrDisallowedIP, got %v", err)
	}

	// Configured local loopback proxy IS permitted to connect (corporate/local proxy).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback: %v", err)
	}
	defer ln.Close()
	accepted := make(chan struct{})
	go func() {
		c, acceptErr := ln.Accept()
		if acceptErr == nil && c != nil {
			_ = c.Close()
		}
		close(accepted)
	}()
	localProxyClient := NewHTTPClient(map[string]string{"HTTPS_PROXY": "http://" + ln.Addr().String()})
	localProxyTransport := localProxyClient.Transport.(*http.Transport)
	conn, err = localProxyTransport.DialContext(ctx, "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("expected configured loopback proxy to connect, got %v", err)
	}
	_ = conn.Close()
	<-accepted
}

func TestIsFakeIPProxyAddr(t *testing.T) {
	fakeIPs := []string{
		"198.18.0.0",
		"198.18.0.95",
		"198.18.167.61",
		"198.19.255.255",
		"::ffff:198.18.0.96",
	}
	for _, raw := range fakeIPs {
		addr := netip.MustParseAddr(raw)
		if !isFakeIPProxyAddr(addr) {
			t.Errorf("isFakeIPProxyAddr(%q) = false, want true", raw)
		}
		// Keep 198.18.0.0/15 rejected as a literal public IP.
		if isPublicIP(addr) {
			t.Errorf("isPublicIP(%q) = true, want false", raw)
		}
	}

	nonFakeIPs := []netip.Addr{
		{},
		netip.MustParseAddr("198.17.255.255"),
		netip.MustParseAddr("198.20.0.0"),
		netip.MustParseAddr("198.51.100.1"),
		netip.MustParseAddr("127.0.0.1"),
		netip.MustParseAddr("10.0.0.1"),
		netip.MustParseAddr("172.16.0.1"),
		netip.MustParseAddr("192.168.1.1"),
		netip.MustParseAddr("100.64.0.1"),
		netip.MustParseAddr("169.254.169.254"),
		netip.MustParseAddr("fe80::1"),
		netip.MustParseAddr("fc00::1"),
		netip.MustParseAddr("fd00::1"),
		netip.MustParseAddr("::1"),
		netip.MustParseAddr("64:ff9b::198.18.0.1"),
		netip.MustParseAddr("::ffff:198.18.0.1%eth0"),
	}
	for _, addr := range nonFakeIPs {
		if isFakeIPProxyAddr(addr) {
			t.Errorf("isFakeIPProxyAddr(%q) = true, want false", addr.String())
		}
	}
}

func TestFilterDialAddrsFakeIPAndDisallowedRanges(t *testing.T) {
	t.Run("permits_fakeip_for_validated_public_host", func(t *testing.T) {
		ips := []netip.Addr{
			netip.MustParseAddr("fc00::1234"),
			netip.MustParseAddr("198.18.167.61"),
			netip.MustParseAddr("::ffff:198.18.0.95"),
			netip.MustParseAddr("127.0.0.1"),
		}
		got, err := filterDialAddrs("releases.heylinger.com", ips)
		if err != nil {
			t.Fatalf("filterDialAddrs unexpected error: %v", err)
		}
		want := []netip.Addr{
			netip.MustParseAddr("198.18.167.61"),
			netip.MustParseAddr("198.18.0.95"),
		}
		if !slices.Equal(got, want) {
			t.Fatalf("filterDialAddrs = %v, want %v", got, want)
		}
	})

	t.Run("rejects_disallowed_and_private_resolved_ips", func(t *testing.T) {
		disallowed := []string{
			"127.0.0.1",
			"::1",
			"::ffff:127.0.0.1",
			"10.0.0.1",
			"172.16.0.1",
			"192.168.1.1",
			"100.64.0.1",
			"169.254.169.254",
			"fe80::1",
			"100.100.100.200",
			"fd00:ec2::254",
			"fc00::1",
			"fd00::1",
			"0.0.0.0",
			"::",
			"224.0.0.1",
			"198.51.100.1",
			"64:ff9b::198.18.0.1",
			"::ffff:198.18.0.1%eth0",
		}
		for _, raw := range disallowed {
			got, err := filterDialAddrs("releases.heylinger.com", []netip.Addr{netip.MustParseAddr(raw)})
			if !errors.Is(err, netguard.ErrDisallowedIP) || len(got) != 0 {
				t.Errorf("filterDialAddrs(releases.heylinger.com, [%s]) = (%v, %v), want (nil, ErrDisallowedIP)", raw, got, err)
			}
		}
	})

	t.Run("rejects_non_public_or_literal_hosts_resolving_to_fakeip", func(t *testing.T) {
		badHosts := []string{
			"internal.local",
			"localhost",
			"metadata.google.internal",
			"service.lan",
			"intranet",
			"198.18.1.1",
			"::ffff:198.18.1.1",
			"198.18.1",
			"0xc6.0x12.0x00.0x01",
		}
		fakeIP := []netip.Addr{netip.MustParseAddr("198.18.1.1")}
		for _, host := range badHosts {
			got, err := filterDialAddrs(host, fakeIP)
			if !errors.Is(err, netguard.ErrDisallowedIP) || len(got) != 0 {
				t.Errorf("filterDialAddrs(%q, [198.18.1.1]) = (%v, %v), want (nil, ErrDisallowedIP)", host, got, err)
			}
		}
	})
}

func TestNewHTTPClientDialContextFakeIPAndPolicy(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	t.Run("permits_dns_resolved_fakeip_for_public_host", func(t *testing.T) {
		var dialed []string
		var peerConns []net.Conn
		defer func() {
			for _, c := range peerConns {
				_ = c.Close()
			}
		}()

		client := newHTTPClientWithDialDeps(
			nil,
			func(_ context.Context, _, host string) ([]netip.Addr, error) {
				switch host {
				case "releases.heylinger.com":
					return []netip.Addr{netip.MustParseAddr("198.18.167.61")}, nil
				case "registry.npmmirror.com":
					return []netip.Addr{
						netip.MustParseAddr("fc00::42"),
						netip.MustParseAddr("198.18.0.95"),
					}, nil
				default:
					return nil, fmt.Errorf("unexpected lookup for %q", host)
				}
			},
			func(_ context.Context, _, address string) (net.Conn, error) {
				dialed = append(dialed, address)
				clientConn, serverConn := net.Pipe()
				peerConns = append(peerConns, serverConn)
				return clientConn, nil
			},
		)
		transport := client.Transport.(*http.Transport)

		for _, tc := range []struct {
			input string
			want  string
		}{
			{input: "releases.heylinger.com:443", want: "198.18.167.61:443"},
			{input: "registry.npmmirror.com:443", want: "198.18.0.95:443"},
		} {
			conn, err := transport.DialContext(ctx, "tcp", tc.input)
			if err != nil {
				t.Fatalf("DialContext(%q) unexpected error: %v", tc.input, err)
			}
			_ = conn.Close()
		}
		wantDialed := []string{"198.18.167.61:443", "198.18.0.95:443"}
		if !slices.Equal(dialed, wantDialed) {
			t.Fatalf("dialed addresses = %v, want %v", dialed, wantDialed)
		}
	})

	t.Run("rejects_literal_fakeip_disallowed_dns_ips_and_non_public_hosts", func(t *testing.T) {
		var dialCalled bool
		var lookupHosts []string
		resolvedByHost := map[string][]netip.Addr{
			"loopback.example.com":  {netip.MustParseAddr("127.0.0.1")},
			"rfc1918a.example.com":  {netip.MustParseAddr("10.0.0.1")},
			"rfc1918b.example.com":  {netip.MustParseAddr("172.16.0.1")},
			"rfc1918c.example.com":  {netip.MustParseAddr("192.168.1.1")},
			"cgnat.example.com":     {netip.MustParseAddr("100.64.0.1")},
			"imds.example.com":      {netip.MustParseAddr("169.254.169.254")},
			"linklocal.example.com": {netip.MustParseAddr("fe80::1")},
			"ula.example.com":       {netip.MustParseAddr("fd00::1")},
			"ula2.example.com":      {netip.MustParseAddr("fc00::1")},
			"v6loop.example.com":    {netip.MustParseAddr("::1")},
			"multicast.example.com": {netip.MustParseAddr("224.0.0.1")},
			"unspec.example.com":    {netip.MustParseAddr("0.0.0.0")},
			"internal.local":        {netip.MustParseAddr("198.18.1.1")},
			"localhost":             {netip.MustParseAddr("198.18.1.1")},
		}
		client := newHTTPClientWithDialDeps(
			nil,
			func(_ context.Context, _, host string) ([]netip.Addr, error) {
				lookupHosts = append(lookupHosts, host)
				if ips, ok := resolvedByHost[host]; ok {
					return ips, nil
				}
				return nil, fmt.Errorf("unexpected lookup for %q", host)
			},
			func(_ context.Context, _, _ string) (net.Conn, error) {
				dialCalled = true
				return nil, errors.New("dial must not be called")
			},
		)
		transport := client.Transport.(*http.Transport)

		rejectedAddrs := []string{
			"198.18.1.1:443",
			"[::ffff:198.18.1.1]:443",
			"198.18.1:443",
			"internal.local:443",
			"localhost:443",
			"loopback.example.com:443",
			"rfc1918a.example.com:443",
			"rfc1918b.example.com:443",
			"rfc1918c.example.com:443",
			"cgnat.example.com:443",
			"imds.example.com:443",
			"linklocal.example.com:443",
			"ula.example.com:443",
			"ula2.example.com:443",
			"v6loop.example.com:443",
			"multicast.example.com:443",
			"unspec.example.com:443",
		}
		for _, addr := range rejectedAddrs {
			conn, err := transport.DialContext(ctx, "tcp", addr)
			if conn != nil {
				_ = conn.Close()
			}
			if !errors.Is(err, netguard.ErrDisallowedIP) {
				t.Errorf("DialContext(%q) error = %v, want netguard.ErrDisallowedIP", addr, err)
			}
		}
		if dialCalled {
			t.Fatal("publicDial was invoked for a rejected address")
		}
		for _, forbiddenLookup := range []string{"198.18.1.1", "198.18.1", "internal.local", "localhost"} {
			if slices.Contains(lookupHosts, forbiddenLookup) {
				t.Errorf("DNS lookup was invoked for rejected host %q", forbiddenLookup)
			}
		}
	})
}
