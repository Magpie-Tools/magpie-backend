package support

import (
	"maglane/internal/instanceid"
	"maglane/internal/platform/envvar"
	"strings"
	"sync"
)

const (
	envInstanceID     = "MAGLANE_INSTANCE_ID"
	envInstanceName   = "MAGLANE_INSTANCE_NAME"
	envInstanceRegion = "MAGLANE_INSTANCE_REGION"
)

var (
	instanceNameOnce sync.Once
	instanceNameVal  string
	instanceRegOnce  sync.Once
	instanceRegVal   string
)

func GetInstanceID() string {
	return instanceid.Get()
}

func GetInstanceName() string {
	instanceNameOnce.Do(func() {
		value := strings.TrimSpace(envvar.GetRenamed(envInstanceName))
		if value == "" {
			value = GetInstanceID()
		}
		instanceNameVal = value
	})
	return instanceNameVal
}

func GetInstanceRegion() string {
	instanceRegOnce.Do(func() {
		value := strings.TrimSpace(envvar.GetRenamed(envInstanceRegion))
		if value == "" {
			value = "Unknown"
		}
		instanceRegVal = value
	})
	return instanceRegVal
}
