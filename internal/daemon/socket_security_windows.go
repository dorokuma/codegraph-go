//go:build windows

package daemon

func fallbackSocketBaseDir() string       { return "" }
func verifyPrivateDir(string) error       { return errNoSocketSupport }
func ensurePrivateSocketDir(string) error { return errNoSocketSupport }
func verifySocketForDial(string) error    { return errNoSocketSupport }
