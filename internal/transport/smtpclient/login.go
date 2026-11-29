package smtpclient

import (
	"errors"
	"net/smtp"
	"strings"
)

type smtpLOGIN struct {
	host, username, password string
	challenges               int
}

func (a *smtpLOGIN) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS || !strings.EqualFold(server.Name, a.host) {
		return "", nil, errors.New("SMTP LOGIN requires the configured TLS server")
	}
	return "LOGIN", nil, nil
}

func (a *smtpLOGIN) Next(_ []byte, more bool) ([]byte, error) {
	if more {
		switch a.challenges {
		case 0:
			a.challenges++
			return []byte(a.username), nil
		case 1:
			a.challenges++
			return []byte(a.password), nil
		}
	} else if a.challenges == 2 {
		return nil, nil
	}
	return nil, errors.New("unexpected SMTP LOGIN authentication sequence")
}
