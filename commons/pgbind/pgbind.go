// Package pgbind lets SQL be written with ? placeholders for PostgreSQL.
package pgbind

import (
	"strconv"
	"strings"
)

// Rebind numbers the ? placeholders outside of string literals as $1, $2, ...
func Rebind(query string) string {
	var out strings.Builder
	argIndex := 1
	inSingleQuote := false

	for i := 0; i < len(query); i++ {
		ch := query[i]
		switch ch {
		case '\'':
			out.WriteByte(ch)
			if i+1 < len(query) && query[i+1] == '\'' {
				out.WriteByte(query[i+1])
				i++
				continue
			}
			inSingleQuote = !inSingleQuote
		case '?':
			if inSingleQuote {
				out.WriteByte(ch)
				continue
			}
			out.WriteByte('$')
			out.WriteString(strconv.Itoa(argIndex))
			argIndex++
		default:
			out.WriteByte(ch)
		}
	}

	return out.String()
}
