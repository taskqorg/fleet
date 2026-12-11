package contract

import "regexp"

const AccountProvisionLoginMode = "provision-login"

// A generated binding joins an account name and a host ID, each up to 80 characters.
var AccountBindingName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,160}$`)
