package mcptest

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// zoneEnv names the time zone a child process InZone starts runs in.
const zoneEnv = "MCPTEST_ZONE"

// databaseURL is DATABASE_URL as the test binary started with it, read when
// this package initializes, before a test package's TestMain rewrites it to
// the package's clone, so a child process sets up a clone of its own from it.
var databaseURL = os.Getenv("DATABASE_URL")

// InZone runs the test named test of this test binary in a child process
// whose time zone TZ sets to zone before it starts, and requires it to pass.
// Code that reads days in the server's time zone is tested so because no
// test may assign time.Local while the server's goroutines read it. The
// child's test calls Zone first.
func InZone(t *testing.T, test, zone string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+test+"$", "-test.count=1", "-test.v")
	cmd.Env = append(childEnv(), "TZ="+zone, zoneEnv+"="+zone)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	assert.Contains(t, string(out), "--- PASS: "+test, "the test ran in the child, not skipped:\n%s", out)
}

// Zone returns the time zone InZone started the process in, once TZ is shown
// to have set time.Local to it. It skips a test that InZone did not start.
func Zone(t *testing.T) *time.Location {
	t.Helper()
	zone := os.Getenv(zoneEnv)
	if zone == "" {
		t.Skip("runs only in a child process mcptest.InZone starts")
	}
	location, err := time.LoadLocation(zone)
	require.NoError(t, err)
	noon := func(l *time.Location) int { _, offset := time.Date(2026, 3, 14, 12, 0, 0, 0, l).Zone(); return offset }
	require.Equal(t, noon(location), noon(time.Local), "TZ set the process's time zone to %s", zone)
	return location
}

// childEnv is this process's environment with DATABASE_URL as the binary
// started with it, so the child's TestMain clones the template itself.
func childEnv() []string {
	env := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "DATABASE_URL=") {
			env = append(env, kv)
		}
	}
	if databaseURL != "" {
		env = append(env, "DATABASE_URL="+databaseURL)
	}
	return env
}
