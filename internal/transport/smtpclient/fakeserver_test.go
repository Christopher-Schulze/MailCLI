package smtpclient

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"math/big"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSMTPServer is an in-process SMTP server implementing the subset of
// ESMTP the client uses: greeting, EHLO, STARTTLS, password authentication,
// MAIL, RCPT and DATA. It stores the envelope and payload
// for assertions.
type fakeSMTPServer struct {
	t  *testing.T
	ln net.Listener

	tlsCert tls.Certificate
	closed  chan struct{}

	mu             sync.Mutex
	mailFrom       string
	mailCommand    string
	rcpts          []string
	data           []byte
	authCalls      int
	secureAuth     int
	authMechanism  string
	ehloArguments  []string
	loginResponses int
	dataCalls      int

	authUser              string
	authPass              string
	oauthAccepted         string
	oauthTokens           []string
	authFail              bool
	authFailReply         string
	authAdvertisement     string
	loginPrematureSuccess bool
	loginExtraChallenge   bool
	rejectRcpt            string
	stallGreeting         bool
	noStartTLS            bool
	implicitTLS           bool
	smtpUTF8              bool
	eightBitMIME          bool
	utf8BeforeTLSOnly     bool
	startTLSDelay         time.Duration
	stallStartTLS         bool
	// stallFinalReply withholds the 250 reply after DATA until the server
	// closes, simulating a hung server for ctx-cancel tests.
	stallFinalReply bool
	// dropFinalReply closes the connection after DATA without sending a reply.
	dropFinalReply bool
	// finalReply overrides the complete final response line; it excludes CRLF.
	finalReply string
	// finalReplyBytes writes raw bytes and then closes, for malformed or partial replies.
	finalReplyBytes []byte
	// replyOverrides injects early replies by phase; EHLO_TLS is post-STARTTLS.
	replyOverrides map[string]string
	fragmentBytes  int
}

// newFakeSMTPServer starts the fake; configure runs before the accept loop
// spawns so tests can set behavior without racing the handler goroutine.
func newFakeSMTPServer(t *testing.T, configure ...func(*fakeSMTPServer)) *fakeSMTPServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &fakeSMTPServer{
		t:                 t,
		ln:                ln,
		tlsCert:           selfSignedCert(t),
		closed:            make(chan struct{}),
		authUser:          "user",
		authPass:          "s3cret-app-pw",
		authAdvertisement: "AUTH PLAIN",
	}
	for _, c := range configure {
		c(s)
	}
	t.Cleanup(func() {
		close(s.closed)
		_ = ln.Close()
	})
	go s.serve()
	return s
}

func (s *fakeSMTPServer) host() string { return "127.0.0.1" }

func (s *fakeSMTPServer) clientTLSConfig() *tls.Config {
	roots := x509.NewCertPool()
	roots.AddCert(s.tlsCert.Leaf)
	return &tls.Config{ServerName: s.host(), RootCAs: roots}
}

func (s *fakeSMTPServer) client() *Client {
	return New(WithTLSConfig(s.clientTLSConfig()))
}

func (s *fakeSMTPServer) port() int {
	_, portStr, err := net.SplitHostPort(s.ln.Addr().String())
	if err != nil {
		s.t.Fatalf("split addr: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		s.t.Fatalf("port: %v", err)
	}
	return port
}

func (s *fakeSMTPServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		if s.implicitTLS {
			conn = tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{s.tlsCert}})
		}
		go s.handle(conn, s.implicitTLS)
	}
}

func (s *fakeSMTPServer) handle(conn net.Conn, isTLS bool) {
	if s.fragmentBytes > 0 {
		conn = &fragmentSMTPConn{Conn: conn, chunk: s.fragmentBytes}
	}
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)

	if s.stallGreeting {
		select {
		case <-s.closed:
		case <-time.After(30 * time.Second):
		}
		return
	}
	greeting := "220 fake ESMTP ready"
	if override, ok := s.replyOverrides["greeting"]; ok {
		greeting = override
	}
	if !writeLine(conn, greeting) {
		return
	}

	for {
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.TrimRight(line, "\r\n")
		upper := strings.ToUpper(cmd)
		phase, arguments, _ := strings.Cut(upper, " ")
		if phase == "EHLO" {
			_, argument, _ := strings.Cut(cmd, " ")
			s.mu.Lock()
			s.ehloArguments = append(s.ehloArguments, argument)
			s.mu.Unlock()
			if isTLS {
				phase = "EHLO_TLS"
			}
		}
		if phase == "AUTH" {
			mechanism, _, _ := strings.Cut(arguments, " ")
			s.mu.Lock()
			s.authCalls++
			s.authMechanism = mechanism
			if isTLS {
				s.secureAuth++
			}
			s.mu.Unlock()
		}
		if override, ok := s.replyOverrides[phase]; ok {
			if !writeLine(conn, override) {
				return
			}
			continue
		}
		switch {
		case strings.HasPrefix(upper, "EHLO"):
			if !writeLine(conn, "250-fake greets you") {
				return
			}
			if !s.noStartTLS && !writeLine(conn, "250-STARTTLS") {
				return
			}
			if (s.smtpUTF8 || (s.utf8BeforeTLSOnly && !isTLS)) && !writeLine(conn, "250-SMTPUTF8") {
				return
			}
			if s.eightBitMIME && !writeLine(conn, "250-8BITMIME") {
				return
			}
			advertisement := s.authAdvertisement
			if !isTLS {
				advertisement = "AUTH PLAIN"
			} else if advertisement == "" {
				advertisement = "OK"
			}
			if !writeLine(conn, "250 "+advertisement) {
				return
			}
		case upper == "STARTTLS":
			if isTLS {
				if !writeLine(conn, "503 5.5.1 Already in TLS") {
					return
				}
				continue
			}
			if s.startTLSDelay > 0 {
				time.Sleep(s.startTLSDelay)
			}
			if !writeLine(conn, "220 2.0.0 Ready to start TLS") {
				return
			}
			if s.stallStartTLS {
				select {
				case <-s.closed:
				case <-time.After(30 * time.Second):
				}
				return
			}
			tlsConn := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{s.tlsCert}})
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			conn = tlsConn
			r = bufio.NewReader(tlsConn)
			isTLS = true
		case strings.HasPrefix(upper, "AUTH PLAIN"):
			payload := strings.TrimSpace(cmd[len("AUTH PLAIN"):])
			decoded, decErr := base64.StdEncoding.DecodeString(payload)
			parts := strings.SplitN(string(decoded), "\x00", 3)
			if decErr != nil || len(parts) != 3 || parts[1] != s.authUser || parts[2] != s.authPass || s.authFail {
				reply := "535 5.7.8 Error: authentication failed"
				if s.authFailReply != "" {
					reply = s.authFailReply
				}
				if !writeLine(conn, reply) {
					return
				}
				continue
			}
			if !writeLine(conn, "235 2.7.0 Accepted") {
				return
			}
		case upper == "AUTH LOGIN":
			if !s.handleLogin(conn, r) {
				return
			}
		case strings.HasPrefix(upper, "AUTH XOAUTH2 "):
			decoded, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(cmd[len("AUTH XOAUTH2 "):]))
			_, bearer, _ := strings.Cut(string(decoded), "auth=Bearer ")
			token, _, _ := strings.Cut(bearer, "\x01")
			s.mu.Lock()
			s.oauthTokens = append(s.oauthTokens, token)
			s.mu.Unlock()
			reply := "235 2.7.0 Accepted"
			if token == "" || token != s.oauthAccepted {
				reply = "535 5.7.8 Error: authentication failed"
			}
			if !writeLine(conn, reply) {
				return
			}
		case upper == "*":
			if !writeLine(conn, "501 authentication canceled") {
				return
			}
		case strings.HasPrefix(upper, "MAIL FROM:"):
			s.mu.Lock()
			s.mailFrom = extractAddress(cmd)
			s.mailCommand = cmd
			s.mu.Unlock()
			if !writeLine(conn, "250 2.1.0 OK") {
				return
			}
		case strings.HasPrefix(upper, "RCPT TO:"):
			addr := extractAddress(cmd)
			if addr == s.rejectRcpt {
				if !writeLine(conn, "550 5.1.1 User unknown") {
					return
				}
				continue
			}
			s.mu.Lock()
			s.rcpts = append(s.rcpts, addr)
			s.mu.Unlock()
			if !writeLine(conn, "250 2.1.5 OK") {
				return
			}
		case upper == "DATA":
			s.mu.Lock()
			s.dataCalls++
			s.mu.Unlock()
			if !writeLine(conn, "354 End data with <CR><LF>.<CR><LF>") {
				return
			}
			payload, err := readData(r)
			if err != nil {
				return
			}
			s.mu.Lock()
			s.data = payload
			s.mu.Unlock()
			if s.stallFinalReply {
				select {
				case <-s.closed:
					return
				case <-time.After(30 * time.Second):
					return
				}
			}
			if s.dropFinalReply {
				return
			}
			if s.finalReplyBytes != nil {
				_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
				_, _ = conn.Write(s.finalReplyBytes)
				return
			}
			finalReply := s.finalReply
			if finalReply == "" {
				finalReply = "250 2.0.0 OK: queued"
			}
			if !writeLine(conn, finalReply) {
				return
			}
		case upper == "QUIT":
			writeLine(conn, "221 2.0.0 Bye")
			return
		default:
			if !writeLine(conn, "500 5.5.2 Unrecognized command") {
				return
			}
		}
	}
}

func (s *fakeSMTPServer) handleLogin(conn net.Conn, reader *bufio.Reader) bool {
	if s.loginPrematureSuccess {
		return writeLine(conn, "235 2.7.0 Premature success")
	}
	for _, challenge := range []struct {
		prompt, answer string
	}{{"User Name", s.authUser}, {"Password:", s.authPass}} {
		if !writeLine(conn, "334 "+base64.StdEncoding.EncodeToString([]byte(challenge.prompt))) {
			return false
		}
		line, err := reader.ReadString('\n')
		if err != nil {
			return false
		}
		s.mu.Lock()
		s.loginResponses++
		s.mu.Unlock()
		answer, err := base64.StdEncoding.DecodeString(strings.TrimSpace(line))
		if err != nil || string(answer) != challenge.answer {
			return writeLine(conn, "535 5.7.8 Error: authentication failed")
		}
	}
	if s.authFail {
		return writeLine(conn, "535 5.7.139 rejected "+s.authPass)
	}
	if s.loginExtraChallenge {
		return writeLine(conn, "334 "+base64.StdEncoding.EncodeToString([]byte("Unexpected third challenge")))
	}
	return writeLine(conn, "235 2.7.0 Accepted")
}

func writeLine(conn net.Conn, line string) bool {
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, err := conn.Write([]byte(line + "\r\n"))
	return err == nil
}

// readData reads the DATA payload until the terminating "." line, undoing
// dot-stuffing.
func readData(r *bufio.Reader) ([]byte, error) {
	var buf bytes.Buffer
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "." {
			return buf.Bytes(), nil
		}
		trimmed = strings.TrimPrefix(trimmed, ".")
		buf.WriteString(trimmed)
		buf.WriteString("\r\n")
	}
}

// extractAddress pulls the addr-spec out of "MAIL FROM:<a@b>" style commands.
func extractAddress(cmd string) string {
	_, after, ok := strings.Cut(cmd, ":")
	if !ok {
		return ""
	}
	addr := strings.TrimSpace(after)
	end := strings.LastIndexByte(addr, '>')
	if !strings.HasPrefix(addr, "<") || end < 1 {
		return ""
	}
	return addr[1:end]
}

// selfSignedCert generates a throwaway certificate for the fake server.
func selfSignedCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:              []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("cert: %v", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse fixture certificate: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}
