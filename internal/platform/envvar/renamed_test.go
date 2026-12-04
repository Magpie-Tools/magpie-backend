package envvar

import (
	"os"
	"testing"
)

func TestGetRenamed(t *testing.T) {
	const current, legacy = "MAGLANE_INSTANCE_SCOPE", "MAGPIE_INSTANCE_SCOPE"
	t.Setenv(legacy, "previous")
	t.Setenv(current, "current")

	if got := GetRenamed(current); got != "current" {
		t.Fatalf("with both set: %q, want current", got)
	}
	t.Setenv(current, "")
	if got := GetRenamed(current); got != "" {
		t.Fatalf("with new value explicitly empty: %q, want empty", got)
	}
	if err := os.Unsetenv(current); err != nil {
		t.Fatal(err)
	}
	if got := GetRenamed(current); got != "previous" {
		t.Fatalf("with only legacy value: %q, want previous", got)
	}
}
