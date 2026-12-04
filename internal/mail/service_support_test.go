package mail

func NewServiceWithDraftRoot(gateway Gateway, draftRoot string) *Service {
	return NewServiceWithTransport(gateway, draftRoot, SendTransport{})
}
