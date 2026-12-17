package ssh

// ValidJumpServerToken rejects composite logins and unsafe menu selectors.
func ValidJumpServerToken(value string) bool { return safeMenuToken(value) }

// ValidateJumpServerCommand checks PTY constraints before asset discovery.
func ValidateJumpServerCommand(command string) error {
	return validateJumpServerCommand(command)
}
