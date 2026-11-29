package statepaths

import "mailcli/internal/privatefile"

func resolveHomeOrXDGBase(path string) (string, error) {
	return privatefile.ResolveTrustedBase(path)
}
