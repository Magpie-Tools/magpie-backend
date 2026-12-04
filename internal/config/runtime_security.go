package config

import (
	"os"
	"strconv"
	"strings"

	"maglane/internal/platform/envvar"
)

const envStrictSecretValidation = "STRICT_SECRET_VALIDATION"
const (
	envAppEnvironment     = "APP_ENV"
	envRuntimeEnvironment = "ENVIRONMENT"
	envGoEnvironment      = "GO_ENV"
	envMaglaneEnvironment = "MAGLANE_ENV"
)

func StrictSecretValidationEnabled() bool {
	defaultValue := InProductionMode || RuntimeEnvironmentIndicatesProduction()

	raw, exists := os.LookupEnv(envStrictSecretValidation)
	if !exists {
		return defaultValue
	}

	parsed, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return defaultValue
	}

	return parsed
}

func runtimeEnvironmentIndicatesProduction() bool {
	return RuntimeEnvironmentIndicatesProduction()
}

func RuntimeEnvironmentIndicatesProduction() bool {
	for _, key := range []string{envAppEnvironment, envRuntimeEnvironment, envGoEnvironment} {
		value := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
		switch value {
		case "prod", "production":
			return true
		}
	}
	value := strings.ToLower(strings.TrimSpace(envvar.GetRenamed(envMaglaneEnvironment)))
	return value == "prod" || value == "production"
}
