package support

import (
	"strconv"

	"maglane/internal/platform/envvar"
)

const (
	allowInsecureUpstreamTLSEnv = "MAGLANE_ALLOW_INSECURE_UPSTREAM_TLS"
)

func AllowInsecureUpstreamTLS() bool {
	allowed, _ := strconv.ParseBool(envvar.GetRenamed(allowInsecureUpstreamTLSEnv))
	return allowed
}
