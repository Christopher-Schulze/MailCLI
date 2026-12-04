package cli

import "mailcli/internal/mail"

func guidanceForResponse(command string, data responseData, err error) mail.OperationGuidance {
	return nativePlatformContract().guidanceForResponse(command, data, err)
}
