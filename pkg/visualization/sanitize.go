package visualization

import (
	"strings"
	"unicode"
)

// printable drops control characters, so object fields cannot drive the terminal.
func printable(text string) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, text)
}
