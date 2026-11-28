package smtpclient

import (
	"errors"
	"net/smtp"
	"strings"
)

type smtpXOAUTH2 struct {
	host       string
	response   []byte
	challenged bool
}

func (a *smtpXOAUTH2) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS || !strings.EqualFold(server.Name, a.host) {
		return "", nil, errors.New("SMTP XOAUTH2 requires the configured TLS server")
	}
	return "XOAUTH2", a.response, nil
}

func (a *smtpXOAUTH2) Next(_ []byte, more bool) ([]byte, error) {
	if a.challenged {
		return nil, errors.New("SMTP XOAUTH2 did not complete successfully")
	}
	if more {
		a.challenged = true
		return []byte{}, nil
	}
	return nil, nil
}
