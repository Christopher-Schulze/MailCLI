package cli

func commandCapabilityFor(contract commandContract) (commandCapability, error) {
	schema, err := checkedSchemaForCommand(contract.ID)
	if err != nil {
		return commandCapability{}, err
	}
	return nativePlatformContract().commandCapabilityFor(contract, schema), nil
}

func commandRootContracts() []commandContract {
	return nativePlatformContract().commandRootContracts()
}
