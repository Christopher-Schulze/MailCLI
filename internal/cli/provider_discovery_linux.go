package cli

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	stdmail "net/mail"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/net/publicsuffix"

	"mailcli/internal/accounts"
	"mailcli/internal/mailoauth"
	"mailcli/internal/transport"
)

const (
	thunderbirdLookup      = "thunderbird"
	linuxDiscoveryTimeout  = 2 * time.Second
	linuxDiscoveryMaxBytes = 64 << 10
)

type linuxProviderDiscovery struct {
	resolver *net.Resolver
	client   *http.Client
}

func newLinuxProviderDiscovery() linuxProviderDiscovery {
	return linuxProviderDiscovery{resolver: net.DefaultResolver, client: &http.Client{
		Timeout: linuxDiscoveryTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

type linuxDiscoveryAddress struct {
	address, local, domain string
}

func parseLinuxDiscoveryAddress(value string) (linuxDiscoveryAddress, error) {
	parsed, err := stdmail.ParseAddress(value)
	if err != nil || parsed.Name != "" || parsed.Address != value || len(value) > 320 {
		return linuxDiscoveryAddress{}, &commandError{code: "invalid_argument", message: "enter one plain email address"}
	}
	at := strings.LastIndexByte(parsed.Address, '@')
	if at <= 0 || at == len(parsed.Address)-1 {
		return linuxDiscoveryAddress{}, &commandError{code: "invalid_argument", message: "enter one plain email address"}
	}
	domain := linuxDiscoveryDomain(parsed.Address[at+1:])
	return linuxDiscoveryAddress{address: value, local: parsed.Address[:at], domain: domain}, nil
}

func linuxDiscoveryDomain(value string) string {
	host, err := accounts.NormalizeEndpointHost(strings.TrimSuffix(value, "."))
	if err != nil || !strings.Contains(host, ".") {
		return ""
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return ""
	}
	return host
}

func linuxPresetDiscovery(address linuxDiscoveryAddress) providerDiscoveryResult {
	smtp, smtpPort, imap, imapPort, err := transport.ProviderHosts(address.address)
	auth, provider := accounts.AuthPassword, mailoauth.ProviderName("")
	username := address.address
	if err == nil {
		switch address.domain {
		case "icloud.com", "me.com", "mac.com":
			username = address.local
		}
	} else {
		smtpPort, imapPort = 587, 993
		switch address.domain {
		case "gmx.com":
			imap, smtp = "imap.gmx.com", "mail.gmx.com"
		case "web.de":
			imap, smtp = "imap.web.de", "smtp.web.de"
		default:
			if guessLinuxOAuthProvider(accounts.Account{}, address.address) != mailoauth.Microsoft {
				return providerDiscoveryResult{}
			}
			doc := linuxDefaultOAuthSetup(address.address, mailoauth.Microsoft, "both")
			imap, smtp = doc.IMAP.Host, doc.SMTP.Host
			auth, provider = accounts.AuthOAuth, mailoauth.Microsoft
		}
	}
	return providerDiscoveryResult{State: "candidate", Source: "preset", AuthMethod: auth, OAuthProvider: string(provider),
		IMAP: &linuxSetupEndpoint{Host: imap, Port: imapPort, TLSMode: accounts.TLSImplicit, Username: username},
		SMTP: &linuxSetupEndpoint{Host: smtp, Port: smtpPort, TLSMode: accounts.TLSStart, Username: address.address}}
}

func (discovery linuxProviderDiscovery) local(ctx context.Context, address linuxDiscoveryAddress) providerDiscoveryResult {
	if result := linuxPresetDiscovery(address); result.State != "" {
		return result
	}
	if address.domain == "" || ctx.Err() != nil {
		return providerDiscoveryResult{}
	}
	srv, stop := context.WithTimeout(ctx, linuxDiscoveryTimeout)
	var pending sync.WaitGroup
	var imap *linuxSetupEndpoint
	pending.Go(func() { imap = discovery.srvEndpoint(srv, address, "imaps", "imap") })
	smtp := discovery.srvEndpoint(srv, address, "submissions", "submission")
	pending.Wait()
	stop()
	result := providerDiscoveryResult{}
	if imap != nil || smtp != nil {
		result = providerDiscoveryResult{State: "candidate", Source: "srv", AuthMethod: accounts.AuthPassword, IMAP: imap, SMTP: smtp}
	}
	if imap != nil && smtp != nil {
		return result
	}
	for _, location := range []string{
		"https://autoconfig." + address.domain + "/mail/config-v1.1.xml",
		"https://" + address.domain + "/.well-known/autoconfig/mail/config-v1.1.xml",
	} {
		found := discovery.autoconfig(ctx, address, address.domain, location)
		if found.State == "" {
			continue
		}
		found.Source = "domain_https"
		if result.State == "" {
			result = found
		} else if result.AuthMethod == found.AuthMethod && result.OAuthProvider == found.OAuthProvider {
			if result.IMAP == nil && found.IMAP != nil {
				result.IMAP = found.IMAP
				if result.Source != found.Source {
					result.Source = "IMAP: " + found.Source + ", SMTP: " + result.Source
				}
			} else if result.SMTP == nil && found.SMTP != nil {
				result.SMTP = found.SMTP
				if result.Source != found.Source {
					result.Source = "IMAP: " + result.Source + ", SMTP: " + found.Source
				}
			}
		} else if found.IMAP != nil && found.SMTP != nil {
			result = found
		}
		if result.IMAP != nil && result.SMTP != nil {
			return result
		}
	}
	return result
}

func (discovery linuxProviderDiscovery) srvEndpoint(ctx context.Context, address linuxDiscoveryAddress,
	implicit, startTLS string) *linuxSetupEndpoint {
	for _, service := range []string{implicit, startTLS} {
		_, records, err := discovery.resolver.LookupSRV(ctx, service, "tcp", address.domain+".")
		if err != nil {
			continue
		}
		for _, record := range records {
			host := linuxDiscoveryDomain(record.Target)
			if host == "" || record.Port == 0 {
				continue
			}
			mode := accounts.TLSImplicit
			if service == startTLS {
				mode = accounts.TLSStart
			}
			return &linuxSetupEndpoint{Host: host, Port: int(record.Port), TLSMode: mode, Username: address.address}
		}
	}
	return nil
}

func (discovery linuxProviderDiscovery) thunderbird(ctx context.Context, address linuxDiscoveryAddress, stderr io.Writer) (providerDiscoveryResult, error) {
	if address.domain == "" {
		return providerDiscoveryResult{}, nil
	}
	fetch := func(domain string) (providerDiscoveryResult, error) {
		if _, err := fmt.Fprintf(stderr, "Querying autoconfig.thunderbird.net for %s.\n", domain); err != nil {
			return providerDiscoveryResult{}, err
		}
		result := discovery.autoconfig(ctx, address, domain, "https://autoconfig.thunderbird.net/v1.1/"+domain)
		if result.State != "" {
			result.Source = thunderbirdLookup
		}
		return result, ctx.Err()
	}
	result, err := fetch(address.domain)
	if err != nil || result.State != "" {
		return result, err
	}
	lookup, stop := context.WithTimeout(ctx, linuxDiscoveryTimeout)
	records, err := discovery.resolver.LookupMX(lookup, address.domain+".")
	stop()
	if err != nil || len(records) == 0 {
		return providerDiscoveryResult{}, ctx.Err()
	}
	host := linuxDiscoveryDomain(records[0].Host)
	if host == "" {
		return providerDiscoveryResult{}, nil
	}
	hint, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		return providerDiscoveryResult{}, nil
	}
	for _, specific := range []string{"mail.protection.outlook.com", "olc.protection.outlook.com"} {
		if host == specific || strings.HasSuffix(host, "."+specific) {
			hint = specific
			break
		}
	}
	if hint == address.domain {
		return providerDiscoveryResult{}, nil
	}
	return fetch(hint)
}

type linuxAutoconfigServer struct {
	Type string   `xml:"type,attr"`
	Host string   `xml:"hostname"`
	Port int      `xml:"port"`
	TLS  string   `xml:"socketType"`
	User string   `xml:"username"`
	Auth []string `xml:"authentication"`
}

func (discovery linuxProviderDiscovery) autoconfig(ctx context.Context, address linuxDiscoveryAddress,
	domain, location string) (result providerDiscoveryResult) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return providerDiscoveryResult{}
	}
	response, err := discovery.client.Do(req)
	if err != nil {
		return providerDiscoveryResult{}
	}
	defer func() {
		if response.Body.Close() != nil {
			result = providerDiscoveryResult{}
		}
	}()
	if response.StatusCode != http.StatusOK {
		return providerDiscoveryResult{}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, linuxDiscoveryMaxBytes+1))
	if err != nil || len(body) > linuxDiscoveryMaxBytes {
		return providerDiscoveryResult{}
	}
	var config struct {
		XMLName   xml.Name `xml:"clientConfig"`
		Version   string   `xml:"version,attr"`
		Providers []struct {
			Domains  []string                `xml:"domain"`
			Incoming []linuxAutoconfigServer `xml:"incomingServer"`
			Outgoing []linuxAutoconfigServer `xml:"outgoingServer"`
		} `xml:"emailProvider"`
	}
	if xml.Unmarshal(body, &config) != nil || config.Version != "1.1" {
		return providerDiscoveryResult{}
	}
	for _, provider := range config.Providers {
		matches := false
		for _, value := range provider.Domains {
			matches = matches || linuxDiscoveryDomain(strings.TrimSpace(value)) == domain
		}
		if !matches {
			continue
		}
		passwordIMAP, oauthIMAP := linuxAutoconfigEndpoints(provider.Incoming, address, "imap")
		passwordSMTP, oauthSMTP := linuxAutoconfigEndpoints(provider.Outgoing, address, "smtp")
		if passwordIMAP != nil && passwordSMTP != nil {
			return providerDiscoveryResult{State: "candidate", AuthMethod: accounts.AuthPassword, IMAP: passwordIMAP, SMTP: passwordSMTP}
		}
		var single providerDiscoveryResult
		for _, name := range []mailoauth.ProviderName{mailoauth.Google, mailoauth.Microsoft} {
			imap := mailoauth.MailEndpoint(name, linuxPasswordEndpoint(oauthIMAP, address.address, "IMAP", ""), false)
			smtp := mailoauth.MailEndpoint(name, linuxPasswordEndpoint(oauthSMTP, address.address, "SMTP", ""), true)
			if imap && smtp {
				return providerDiscoveryResult{State: "candidate", AuthMethod: accounts.AuthOAuth, OAuthProvider: string(name), IMAP: oauthIMAP, SMTP: oauthSMTP}
			}
			if (imap || smtp) && single.State == "" {
				single = providerDiscoveryResult{State: "candidate", AuthMethod: accounts.AuthOAuth, OAuthProvider: string(name)}
				if imap {
					single.IMAP = oauthIMAP
				} else {
					single.SMTP = oauthSMTP
				}
			}
		}
		if passwordIMAP != nil || passwordSMTP != nil {
			return providerDiscoveryResult{State: "candidate", AuthMethod: accounts.AuthPassword, IMAP: passwordIMAP, SMTP: passwordSMTP}
		}
		if single.State != "" {
			return single
		}
	}
	return providerDiscoveryResult{}
}

func linuxAutoconfigEndpoints(servers []linuxAutoconfigServer, address linuxDiscoveryAddress,
	protocol string) (password, oauth *linuxSetupEndpoint) {
	for _, server := range servers {
		if server.Type != protocol || server.Port < 1 || server.Port > 65535 {
			continue
		}
		host := linuxDiscoveryDomain(strings.TrimSpace(server.Host))
		if host == "" {
			continue
		}
		var mode accounts.TLSMode
		switch strings.TrimSpace(server.TLS) {
		case "SSL":
			mode = accounts.TLSImplicit
		case "STARTTLS":
			mode = accounts.TLSStart
		default:
			continue
		}
		user := strings.TrimSpace(server.User)
		switch user {
		case "%EMAILADDRESS%":
			user = address.address
		case "%EMAILLOCALPART%":
			user = address.local
		}
		if user == "" || len(user) > 1024 || strings.Contains(user, "%") || strings.ContainsFunc(user, unicode.IsControl) {
			continue
		}
		endpoint := &linuxSetupEndpoint{Host: host, Port: server.Port, TLSMode: mode, Username: user}
		for _, auth := range server.Auth {
			switch strings.TrimSpace(auth) {
			case "password-cleartext":
				if password == nil {
					password = endpoint
				}
			case "OAuth2":
				if oauth == nil && user == address.address {
					oauth = endpoint
				}
			}
		}
	}
	return password, oauth
}

func reportLinuxDiscovery(ctx context.Context, sender, lookup string, jsonOutput bool, stdout, stderr io.Writer) int {
	const command = "accounts.setup"
	if lookup != "" && lookup != thunderbirdLookup {
		return failCommand(command, jsonOutput, &commandError{code: "invalid_argument", message: "--provider-lookup must be thunderbird when selected", flag: "--provider-lookup"}, stdout, stderr)
	}
	address, err := parseLinuxDiscoveryAddress(sender)
	if err != nil {
		return failCommand(command, jsonOutput, err, stdout, stderr)
	}
	discovery := newLinuxProviderDiscovery()
	result := discovery.local(ctx, address)
	if result.State == "" && lookup == thunderbirdLookup && ctx.Err() == nil {
		result, err = discovery.thunderbird(ctx, address, stderr)
	}
	if err := errors.Join(err, ctx.Err()); err != nil {
		return failCommand(command, jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	if result.State == "" {
		result.State = "unknown_provider"
	}
	result = completeLinuxDiscovery(result, address.address)
	if jsonOutput {
		return writeSuccess(stdout, command, responseData{ProviderDiscovery: &result})
	}
	if err := writeLinuxDiscovery(stdout, result); err != nil {
		return failCommand(command, jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	return 0
}

func writeLinuxDiscovery(output io.Writer, result providerDiscoveryResult) error {
	if result.State == "unknown_provider" {
		_, err := fmt.Fprintln(output, "No TLS settings were found. Obtain the endpoints from your provider and configure them manually.")
		return err
	}
	if _, err := fmt.Fprintf(output, "Proposed settings (%s)\n", result.Source); err != nil {
		return err
	}
	for _, leg := range []struct {
		name     string
		endpoint *linuxSetupEndpoint
	}{{"IMAP", result.IMAP}, {"SMTP", result.SMTP}} {
		if leg.endpoint == nil {
			continue
		}
		endpoint := leg.endpoint
		if _, err := fmt.Fprintf(output, "%s %s (%s, %s, login %q)\n", leg.name,
			net.JoinHostPort(endpoint.Host, strconv.Itoa(endpoint.Port)), endpoint.TLSMode, result.AuthMethod, endpoint.Username); err != nil {
			return err
		}
	}
	if result.OAuthProvider != "" {
		_, err := fmt.Fprintf(output, "Authorize with: mailcli accounts authorize %s\n", strings.Join(result.authorizeArgs(), " "))
		return err
	}
	return nil
}

// completeLinuxDiscovery binds a candidate to the address it was discovered
// for and records which protocols an OAuth candidate authorizes.
func completeLinuxDiscovery(result providerDiscoveryResult, address string) providerDiscoveryResult {
	if result.AuthMethod != accounts.AuthOAuth {
		return result
	}
	result.address = address
	switch {
	case result.IMAP != nil && result.SMTP != nil:
		result.OAuthProtocol = "both"
	case result.IMAP != nil:
		result.OAuthProtocol = "imap"
	default:
		result.OAuthProtocol = "smtp"
	}
	return result
}
