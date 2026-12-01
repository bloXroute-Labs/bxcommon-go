package logger

import "strings"

// redactedValue replaces the value of a sensitive command-line flag in logged arguments.
const redactedValue = "<redacted>"

// sensitiveFlagFragments are substrings of flag names whose values are credentials. A flag
// whose name contains any of them has its value replaced before the startup arguments are
// logged: auth headers (base64 "accountID:secretHash"), passwords, private keys, API keys,
// tokens and DSNs carrying a password. Matching by fragment rather than by an exact list keeps
// flags added later safe by default; over-matching only hides a value from the log.
var sensitiveFlagFragments = []string{
	"auth",
	"secret",
	"password",
	"passwd",
	"token",
	"private-key",
	"privatekey",
	"api-key",
	"apikey",
	"dsn",
	"credential",
	"mnemonic",
}

// isSensitiveFlag reports whether name (without leading dashes or "=value") names a flag
// whose value must not be logged.
func isSensitiveFlag(name string) bool {
	name = strings.ToLower(name)
	for _, fragment := range sensitiveFlagFragments {
		if strings.Contains(name, fragment) {
			return true
		}
	}
	return false
}

// RedactArgs returns a copy of command-line args with the values of sensitive flags replaced by
// "<redacted>". Both "--flag value" and "--flag=value" forms are handled, with one or two leading
// dashes. In the "--flag value" form the next argument is treated as the value unless it is
// itself a flag, so a sensitive boolean flag followed by another flag is left alone. Everything
// after a bare "--" is positional and kept as is.
func RedactArgs(args []string) []string {
	out := make([]string, len(args))
	copy(out, args)

	for i := 0; i < len(out); i++ {
		arg := out[i]
		if arg == "--" {
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			continue
		}

		name := strings.TrimLeft(arg, "-")
		if eq := strings.IndexByte(name, '='); eq >= 0 {
			if isSensitiveFlag(name[:eq]) {
				out[i] = arg[:len(arg)-len(name)] + name[:eq+1] + redactedValue
			}
			continue
		}

		if isSensitiveFlag(name) && i+1 < len(out) && !strings.HasPrefix(out[i+1], "-") {
			out[i+1] = redactedValue
			i++
		}
	}

	return out
}
