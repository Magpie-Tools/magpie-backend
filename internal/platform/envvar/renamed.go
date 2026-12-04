// Package envvar reads environment variables shared by the runtime packages.
package envvar

import (
	"os"
	"strings"
)

// GetRenamed reads a MAGLANE_ setting, falling back to MAGPIE_ only when the
// new variable is unset. An explicitly empty value clears the old setting.
func GetRenamed(name string) string {
	if value, ok := os.LookupEnv(name); ok {
		return value
	}
	return os.Getenv("MAGPIE_" + strings.TrimPrefix(name, "MAGLANE_"))
}
