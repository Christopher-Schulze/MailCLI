//go:build !linux

package mail

import "context"

func (s *Service) linuxSignatureAccountCatalog(context.Context) ([]signatureAccountInfo, bool, error) {
	return nil, false, nil
}
