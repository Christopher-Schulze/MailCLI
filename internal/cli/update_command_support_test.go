package cli

func validateUpdateURL(value string, allowInsecure bool) error {
	policy := githubUpdateURLPolicy()
	policy.allowHTTP = allowInsecure
	return policy.validate(value)
}
