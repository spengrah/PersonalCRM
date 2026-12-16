package tests

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"personal-crm/backend/internal/health"
	"personal-crm/backend/tests/zonetest"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockDatabaseChecker implements health.DatabaseChecker for testing
type mockDatabaseChecker struct {
	shouldError bool
	err         error
}

func (m *mockDatabaseChecker) HealthCheck(ctx context.Context) error {
	if m.shouldError {
		if m.err != nil {
			return m.err
		}
		return errors.New("database connection failed")
	}
	return nil
}

func TestHealthEndpoint_Healthy(t *testing.T) {
	gin.SetMode(gin.TestMode)

	mockDB := &mockDatabaseChecker{shouldError: false}
	healthChecker := health.NewHealthChecker(mockDB, 5*time.Second, health.Deps{})

	router := gin.New()
	router.GET("/health", healthChecker.Handler)

	req, err := http.NewRequest("GET", "/health", nil)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	// Should return 200 when healthy
	assert.Equal(t, http.StatusOK, w.Code)

	var response health.HealthResponse
	err = json.Unmarshal(w.Body.Bytes(), &response)
	require.NoError(t, err)

	// Verify status
	assert.Equal(t, "healthy", response.Status)

	// Verify timestamp is present
	assert.NotEmpty(t, response.Timestamp)

	// Verify version info
	assert.NotEmpty(t, response.Version.Version)

	// Verify database component is healthy
	dbStatus, ok := response.Components["database"]
	assert.True(t, ok, "database component should be present")
	assert.Equal(t, "healthy", dbStatus.Status)
	assert.NotNil(t, dbStatus.ResponseTime)
	assert.Nil(t, dbStatus.Error)

	// Verify system info is present
	require.NotNil(t, response.System)
	assert.NotEmpty(t, response.System.Uptime)
	assert.NotEmpty(t, response.System.GoVersion)
	assert.Greater(t, response.System.NumGoroutine, 0)
	assert.NotEmpty(t, response.System.MemoryAlloc)

	// Check content type
	assert.Equal(t, "application/json; charset=utf-8", w.Header().Get("Content-Type"))
}

func TestHealthEndpoint_Degraded(t *testing.T) {
	gin.SetMode(gin.TestMode)

	mockDB := &mockDatabaseChecker{
		shouldError: true,
		err:         errors.New("connection refused"),
	}
	healthChecker := health.NewHealthChecker(mockDB, 5*time.Second, health.Deps{})

	router := gin.New()
	router.GET("/health", healthChecker.Handler)

	req, err := http.NewRequest("GET", "/health", nil)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	// Should return 503 when degraded
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)

	var response health.HealthResponse
	err = json.Unmarshal(w.Body.Bytes(), &response)
	require.NoError(t, err)

	// Verify status is degraded
	assert.Equal(t, "degraded", response.Status)

	// Verify database component is unhealthy
	dbStatus, ok := response.Components["database"]
	assert.True(t, ok, "database component should be present")
	assert.Equal(t, "unhealthy", dbStatus.Status)
	require.NotNil(t, dbStatus.Error)
	assert.Contains(t, *dbStatus.Error, "connection refused")
}

func TestHealthEndpoint_NoDatabaseConfigured(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Pass nil database
	healthChecker := health.NewHealthChecker(nil, 5*time.Second, health.Deps{})

	router := gin.New()
	router.GET("/health", healthChecker.Handler)

	req, err := http.NewRequest("GET", "/health", nil)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	// Should return 503 when no database
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)

	var response health.HealthResponse
	err = json.Unmarshal(w.Body.Bytes(), &response)
	require.NoError(t, err)

	// Verify status is degraded
	assert.Equal(t, "degraded", response.Status)

	// Verify database component shows not configured
	dbStatus, ok := response.Components["database"]
	assert.True(t, ok, "database component should be present")
	assert.Equal(t, "unhealthy", dbStatus.Status)
	require.NotNil(t, dbStatus.Error)
	assert.Contains(t, *dbStatus.Error, "not configured")
}

func TestHealthResponse_JSONFormat(t *testing.T) {
	gin.SetMode(gin.TestMode)

	mockDB := &mockDatabaseChecker{shouldError: false}
	healthChecker := health.NewHealthChecker(mockDB, 5*time.Second, health.Deps{})

	router := gin.New()
	router.GET("/health", healthChecker.Handler)

	req, err := http.NewRequest("GET", "/health", nil)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	// Parse as generic map to verify JSON structure
	var rawResponse map[string]interface{}
	err = json.Unmarshal(w.Body.Bytes(), &rawResponse)
	require.NoError(t, err)

	// Verify top-level fields exist
	assert.Contains(t, rawResponse, "status")
	assert.Contains(t, rawResponse, "probe")
	assert.Contains(t, rawResponse, "timestamp")
	assert.Contains(t, rawResponse, "version")
	assert.Contains(t, rawResponse, "components")
	assert.Contains(t, rawResponse, "system")

	// Bare /health is the liveness probe.
	assert.Equal(t, "liveness", rawResponse["probe"])

	// Verify version structure
	version, ok := rawResponse["version"].(map[string]interface{})
	require.True(t, ok)
	assert.Contains(t, version, "version")
	assert.Contains(t, version, "build_time")
	assert.Contains(t, version, "git_commit")

	// Verify components structure: database is always present; river/sync/disk
	// are added by this train.
	components, ok := rawResponse["components"].(map[string]interface{})
	require.True(t, ok)
	assert.Contains(t, components, "database")
	assert.Contains(t, components, "river")
	assert.Contains(t, components, "sync")
	assert.Contains(t, components, "disk")

	// Verify database component structure AND that its serialization stays
	// byte-shape-compatible: it must NOT carry a details key (the cutover
	// runbook's "database":{"status":"healthy" prefix grep depends on this).
	dbComponent, ok := components["database"].(map[string]interface{})
	require.True(t, ok)
	assert.Contains(t, dbComponent, "status")
	assert.NotContains(t, dbComponent, "details")
}

// TestHealthEndpoint_StampedBuildInfo verifies that the build-time -ldflags
// stamp (Version/BuildTime/GitCommit) round-trips through /health verbatim.
// This is the load-bearing contract for the deploy health gate, which compares
// the reported git_commit against the pinned image SHA.
//
// NOTE: this test is deliberately SERIAL (no t.Parallel()) because it mutates
// the package-level health.Version/BuildTime/GitCommit vars that the other
// (read-only) health tests consume; running it serial with save/restore avoids
// a -race data race (testing-rules exception: global-mutation test).
func TestHealthEndpoint_StampedBuildInfo(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Save and restore the package-level stamp vars around the mutation.
	prevVersion, prevBuildTime, prevGitCommit := health.Version, health.BuildTime, health.GitCommit
	defer func() {
		health.Version, health.BuildTime, health.GitCommit = prevVersion, prevBuildTime, prevGitCommit
	}()

	const (
		wantVersion   = "abc1234"
		wantBuildTime = "2026-06-12T00:00:00Z"
		wantGitCommit = "abc1234def5678abc1234def5678abc1234def56"
	)
	health.Version, health.BuildTime, health.GitCommit = wantVersion, wantBuildTime, wantGitCommit

	mockDB := &mockDatabaseChecker{shouldError: false}
	healthChecker := health.NewHealthChecker(mockDB, 5*time.Second, health.Deps{})

	router := gin.New()
	router.GET("/health", healthChecker.Handler)

	req, err := http.NewRequest("GET", "/health", nil)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)

	var response health.HealthResponse
	err = json.Unmarshal(w.Body.Bytes(), &response)
	require.NoError(t, err)

	assert.Equal(t, wantVersion, response.Version.Version)
	assert.Equal(t, wantBuildTime, response.Version.BuildTime)
	assert.Equal(t, wantGitCommit, response.Version.GitCommit)
}

// TestHealthEndpoint_Timezone runs TestHealthEndpoint_TimezoneInZone with TZ
// set to a zone name, as the backend image sets it.
func TestHealthEndpoint_Timezone(t *testing.T) {
	t.Parallel()
	zonetest.InZone(t, "TestHealthEndpoint_TimezoneInZone", "America/Chicago")
}

// TestHealthEndpoint_TimezoneInZone is TestHealthEndpoint_Timezone's check in
// a child process: /health names the zone TZ gave the process.
func TestHealthEndpoint_TimezoneInZone(t *testing.T) {
	zone := zonetest.Zone(t)
	t.Parallel()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/health", health.NewHealthChecker(&mockDatabaseChecker{}, 5*time.Second, health.Deps{}).Handler)

	req, err := http.NewRequest("GET", "/health", nil)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	var response health.HealthResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	require.NotNil(t, response.System)
	// spec: CAD-062.health-names-zone
	assert.Equal(t, zone.String(), response.System.Timezone)
}
