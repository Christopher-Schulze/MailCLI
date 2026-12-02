package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"mailcli/internal/accounts"
)

func TestLinuxDiscoveryAndSetupConsent(t *testing.T) {
	type testCase struct {
		name, input            string
		wantSource, imap, smtp string
		wantTLS                accounts.TLSMode
		wantEOF                bool
		wantQueries            []string
	}
	tests := []testCase{
		{name: "offline preset", input: "reader@web.de\n\n\n", imap: "imap.web.de", smtp: "smtp.web.de",
			wantSource: "preset", wantTLS: accounts.TLSStart},
		{name: "RFC SRV", input: "reader@srv.example\n\n\n", imap: "imap.srv.example", smtp: "smtp.srv.example",
			wantSource: "srv", wantTLS: accounts.TLSImplicit},
		{name: "domain HTTPS", input: "reader@hosted.example\n\n\n", imap: "imap.provider.example", smtp: "smtp.provider.example",
			wantSource: "domain_https", wantTLS: accounts.TLSStart, wantQueries: []string{"autoconfig.hosted.example/mail/config-v1.1.xml"}},
		{name: "split owner domain HTTPS", input: "reader@split.example\n\n\n", imap: "imap.provider.example", smtp: "smtp.provider.example",
			wantSource: "domain_https", wantTLS: accounts.TLSStart, wantQueries: []string{"autoconfig.split.example/mail/config-v1.1.xml", "split.example/.well-known/autoconfig/mail/config-v1.1.xml"}},
		{name: "complement partial SRV", input: "reader@mixed.example\n\n\n", imap: "imap.srv.example", smtp: "smtp.provider.example",
			wantSource: "IMAP: srv, SMTP: domain_https", wantTLS: accounts.TLSStart, wantQueries: []string{"autoconfig.mixed.example/mail/config-v1.1.xml"}},
		{name: "decline third party", input: "reader@custom.example\nn\n\nsmtp.manual.example\n587\n\n\n\n", smtp: "smtp.manual.example",
			wantSource: "manual", wantTLS: accounts.TLSStart, wantQueries: []string{"autoconfig.custom.example/mail/config-v1.1.xml", "custom.example/.well-known/autoconfig/mail/config-v1.1.xml"}},
		{name: "EOF does not consent", input: "reader@custom.example\ny", wantEOF: true,
			wantQueries: []string{"autoconfig.custom.example/mail/config-v1.1.xml", "custom.example/.well-known/autoconfig/mail/config-v1.1.xml"}},
		{name: "approved MX hint", input: "reader@custom.example\n\n\n\n", imap: "imap.provider.example", smtp: "smtp.provider.example",
			wantSource: "thunderbird", wantTLS: accounts.TLSStart, wantQueries: []string{"autoconfig.custom.example/mail/config-v1.1.xml",
				"custom.example/.well-known/autoconfig/mail/config-v1.1.xml", "autoconfig.thunderbird.net/v1.1/custom.example",
				"autoconfig.thunderbird.net/v1.1/hoster.net"}},
		{name: "decline discovered endpoints", input: "reader@hosted.example\nn\n", wantEOF: true,
			wantQueries: []string{"autoconfig.hosted.example/mail/config-v1.1.xml"}},
	}
	resolver := linuxDiscoveryDNSFixture(t)
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var mu sync.Mutex
			var queries []string
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				queries = append(queries, r.Host+r.URL.RequestURI())
				mu.Unlock()
				if r.Method != http.MethodGet || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "" ||
					r.Header.Get("Cookie") != "" || r.ContentLength > 0 || strings.Contains(r.URL.Path, "reader") {
					t.Error("discovery transmitted data beyond the declared host and path")
				}
				var domain string
				switch r.Host + r.URL.Path {
				case "autoconfig.split.example/mail/config-v1.1.xml", "split.example/.well-known/autoconfig/mail/config-v1.1.xml":
					domain = "split.example"
				case "autoconfig.mixed.example/mail/config-v1.1.xml":
					domain = "mixed.example"
				case "autoconfig.hosted.example/mail/config-v1.1.xml":
					domain = "hosted.example"
				case "autoconfig.thunderbird.net/v1.1/hoster.net":
					domain = "hoster.net"
				default:
					http.NotFound(w, r)
					return
				}
				payload := fmt.Sprintf(`<clientConfig version="1.1"><emailProvider><domain>%s</domain>
					<incomingServer type="imap"><hostname>imap.provider.example</hostname><port>993</port>
					<socketType>SSL</socketType><authentication>password-cleartext</authentication><username>%%EMAILADDRESS%%</username></incomingServer>
					<outgoingServer type="smtp"><hostname>smtp.provider.example</hostname><port>587</port>
					<socketType>STARTTLS</socketType><authentication>password-cleartext</authentication><username>%%EMAILLOCALPART%%</username></outgoingServer>
					</emailProvider></clientConfig>`, domain)
				if domain == "split.example" {
					if strings.HasPrefix(r.Host, "autoconfig.") {
						start, end := strings.Index(payload, "<outgoingServer"), strings.Index(payload, "</outgoingServer>")+len("</outgoingServer>")
						payload = payload[:start] + payload[end:]
					} else {
						start, end := strings.Index(payload, "<incomingServer"), strings.Index(payload, "</incomingServer>")+len("</incomingServer>")
						payload = payload[:start] + payload[end:]
					}
				}
				_, err := io.WriteString(w, payload)
				if err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(server.Close)
			discovery := newLinuxProviderDiscovery()
			discovery.resolver = resolver
			connection := server.Client().Transport.(*http.Transport).Clone()
			connection.TLSClientConfig.ServerName = "example.com"
			connection.Proxy = nil
			connection.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			}
			t.Cleanup(connection.CloseIdleConnections)
			discovery.client.Transport = connection
			var stderr bytes.Buffer
			document, err := readLinuxSetup(t.Context(), strings.NewReader(test.input), &stderr, discovery)
			if test.wantEOF {
				if !errors.Is(err, io.EOF) || document.IMAP != nil || document.SMTP != nil {
					t.Fatalf("incomplete setup accepted a candidate: %v", err)
				}
			} else {
				if err != nil || document.SharedCredential || (document.IMAP == nil && test.imap != "") ||
					(document.IMAP != nil && document.IMAP.Host != test.imap) || document.SMTP == nil ||
					document.SMTP.Host != test.smtp || document.SMTP.TLSMode != test.wantTLS {
					t.Fatalf("unexpected independent setup endpoints: %+v; %v; %s", document, err, &stderr)
				}
				if !strings.Contains(stderr.String(), test.wantSource) || !strings.Contains(stderr.String(), "password") {
					t.Fatalf("setup omitted the candidate source or auth method: %s", &stderr)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(queries, test.wantQueries) {
				t.Fatalf("requests = %q, want %q", queries, test.wantQueries)
			}
			if test.name == "approved MX hint" {
				prompt := strings.Index(stderr.String(), "at autoconfig.thunderbird.net? [Y/n]")
				request := strings.Index(stderr.String(), "Querying autoconfig.thunderbird.net")
				candidate := strings.Index(stderr.String(), "Use these endpoints?")
				if prompt == -1 || request <= prompt || candidate <= request {
					t.Fatalf("lookup disclosure and endpoint confirmation were out of order: %s", &stderr)
				}
			}
		})
	}
}

func TestLinuxDiscoveryCompleteOwnerOAuthReplacesIncompletePassword(t *testing.T) {
	for _, domain := range []string{"mixed.example", "split.example"} {
		t.Run(domain, func(t *testing.T) {
			discovery := newLinuxProviderDiscovery()
			discovery.resolver = linuxDiscoveryDNSFixture(t)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				imap := "<incomingServer type=\"imap\"><hostname>imap.gmail.com</hostname><port>993</port><socketType>SSL</socketType><authentication>OAuth2</authentication><username>%EMAILADDRESS%</username></incomingServer>"
				smtp := "<outgoingServer type=\"smtp\"><hostname>smtp.gmail.com</hostname><port>587</port><socketType>STARTTLS</socketType><authentication>OAuth2</authentication><username>%EMAILADDRESS%</username></outgoingServer>"
				if domain == "split.example" && strings.HasPrefix(r.Host, "autoconfig.") {
					imap = strings.ReplaceAll(imap, "imap.gmail.com", "imap.partial.example")
					imap = strings.ReplaceAll(imap, "OAuth2", "password-cleartext")
					smtp = ""
				}
				if _, err := fmt.Fprintf(w, "<clientConfig version=\"1.1\"><emailProvider><domain>%s</domain>%s%s</emailProvider></clientConfig>", domain, imap, smtp); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			transport := server.Client().Transport.(*http.Transport).Clone()
			transport.Proxy = nil
			transport.TLSClientConfig.ServerName = "example.com"
			transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			}
			defer transport.CloseIdleConnections()
			discovery.client.Transport = transport
			address, err := parseLinuxDiscoveryAddress("reader@" + domain)
			if err != nil {
				t.Fatal(err)
			}
			got := discovery.local(t.Context(), address)
			if got.IMAP == nil || got.SMTP == nil || got.IMAP.Host != "imap.gmail.com" || got.SMTP.Host != "smtp.gmail.com" || got.AuthMethod != accounts.AuthOAuth || got.Source != "domain_https" || got.OAuthProvider != "google" {
				t.Fatalf("discovery: %+v", got)
			}
		})
	}
}

func linuxDiscoveryDNSFixture(t *testing.T) *net.Resolver {
	t.Helper()
	socket, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		var buffer [4096]byte
		for {
			count, peer, err := socket.ReadFrom(buffer[:])
			if err != nil {
				if !errors.Is(err, net.ErrClosed) {
					t.Error(err)
				}
				return
			}
			var request dnsmessage.Message
			if err := request.Unpack(buffer[:count]); err != nil || len(request.Questions) != 1 {
				t.Errorf("decode DNS fixture request: %v", err)
				continue
			}
			question := request.Questions[0]
			reply := dnsmessage.Message{
				Header:    dnsmessage.Header{ID: request.ID, Response: true, Authoritative: true, RecursionAvailable: true},
				Questions: request.Questions,
			}
			var answer dnsmessage.ResourceBody
			switch question.Name.String() {
			case "_imaps._tcp.srv.example.", "_imaps._tcp.mixed.example.":
				answer = &dnsmessage.SRVResource{Target: dnsmessage.MustNewName("imap.srv.example."), Port: 993}
			case "_submissions._tcp.srv.example.":
				answer = &dnsmessage.SRVResource{Target: dnsmessage.MustNewName("smtp.srv.example."), Port: 465}
			case "custom.example.":
				if question.Type == dnsmessage.TypeMX {
					answer = &dnsmessage.MXResource{MX: dnsmessage.MustNewName("mx1.hoster.net."), Pref: 5}
				}
			}
			if answer != nil {
				reply.Answers = []dnsmessage.Resource{{Header: dnsmessage.ResourceHeader{
					Name: question.Name, Type: question.Type, Class: dnsmessage.ClassINET, TTL: 1,
				}, Body: answer}}
			}
			packet, err := reply.Pack()
			if err != nil {
				t.Error(err)
				continue
			}
			if _, err := socket.WriteTo(packet, peer); err != nil {
				t.Error(err)
			}
		}
	}()
	t.Cleanup(func() {
		if err := socket.Close(); err != nil {
			t.Error(err)
		}
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("DNS fixture did not stop")
		}
	})
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp", socket.LocalAddr().String())
	}}
}

func TestLinuxSetupDefaultsTLSFromItsExplicitPort(t *testing.T) {
	for _, test := range []struct {
		protocol       string
		port           int
		override, want accounts.TLSMode
	}{
		{"SMTP", 587, "", accounts.TLSStart}, {"SMTP", 465, "", accounts.TLSImplicit},
		{"IMAP", 143, "", accounts.TLSStart}, {"IMAP", 993, "", accounts.TLSImplicit},
		{"SMTP", 465, accounts.TLSStart, accounts.TLSStart}, {"SMTP", 587, accounts.TLSImplicit, accounts.TLSImplicit},
	} {
		t.Run(fmt.Sprintf("%s/%d/%s", test.protocol, test.port, test.override), func(t *testing.T) {
			endpoint := linuxPasswordEndpoint(&linuxSetupEndpoint{Host: "mail.example.com", Port: test.port, TLSMode: test.override}, "reader@example.com", test.protocol, "")
			if endpoint.Port != test.port || endpoint.TLSMode != test.want {
				t.Fatalf("port and TLS = %d/%s, want %d/%s", endpoint.Port, endpoint.TLSMode, test.port, test.want)
			}
		})
	}
}

func TestLinuxDiscoveryPreviewRunsWithoutConfigurationOrSecrets(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		code int
		want string
	}{
		{"preview", []string{"--discover", "reader@web.de"}, 0, "smtp.web.de"},
		{"explicit lookup with vetted preset", []string{"--discover", "reader@web.de", "--provider-lookup", "thunderbird"}, 0, "smtp.web.de"},
		{"unknown provider", []string{"--discover", "reader@localhost"}, 0, "unknown_provider"},
		{"reject unsupported lookup", []string{"--discover", "reader@web.de", "--provider-lookup", "other"}, 2, ""},
		{"reject credential input before lookup", []string{"--discover", "reader@web.de", "--credential-fd", "3", "--provider-lookup", "thunderbird"}, 2, ""},
		{"lookup requires an address preview", []string{"--provider-lookup", "thunderbird"}, 2, ""},
		{"machine setup requires explicit profile", nil, 2, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			args := append([]string{"accounts", "setup", "--json"}, test.args...)
			var stdout, stderr bytes.Buffer
			if code := Run(t.Context(), newTestService(), args, &stdout, &stderr); code != test.code || stderr.Len() != 0 {
				t.Fatalf("exit/output: %d/%s/%s", code, &stdout, &stderr)
			}
			if test.code == 0 {
				manifest, outputs := fixtureOutputContracts(t)
				validateCommandFixture(t, stdout.Bytes(), manifest, outputs)
				if !strings.Contains(stdout.String(), test.want) || strings.Contains(stdout.String(), "account_change") {
					t.Fatalf("provider preview did not report only the endpoint candidate: %s", &stdout)
				}
			}
		})
	}
}
