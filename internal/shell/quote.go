package shell

import "strings"

// QuoteWord is s as one word of a POSIX shell line, for a caller that writes a
// line itself, such as a file the remote's shell sources.
func QuoteWord(s string) string {
	if s == "" {
		return "''"
	}
	for _, r := range s {
		if !isSafeRune(r) {
			return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		}
	}
	return s
}

// JoinArgs is args as one line that a POSIX shell parses back into args, for a
// caller that hands a command to a script, which runs it with eval.
func JoinArgs(args []string) string {
	parts := make([]string, len(args))
	for i, a := range args {
		parts[i] = QuoteWord(a)
	}
	return strings.Join(parts, " ")
}

func isSafeRune(r rune) bool {
	switch {
	case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		return true
	default:
		return strings.ContainsRune("_-./:=@,", r)
	}
}
