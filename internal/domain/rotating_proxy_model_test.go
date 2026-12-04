package domain

import (
	"maglane/internal/instanceid"
	"testing"
)

func TestDefaultInstanceID_UsesSharedInstanceIdentity(t *testing.T) {
	t.Setenv("MAGLANE_INSTANCE_ID", "")
	t.Setenv("MAGLANE_INSTANCE_ID_FILE", t.TempDir()+"/instance_id")
	instanceid.ResetForTests()
	t.Cleanup(instanceid.ResetForTests)

	got := defaultInstanceID()
	want := instanceid.Get()
	if got != want {
		t.Fatalf("defaultInstanceID() = %q, want shared instance id %q", got, want)
	}
}
