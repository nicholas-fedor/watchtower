package routes

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRegisterSwaggerRoute_PublicAccess verifies that the Swagger UI page
// loads without a token.
func TestRegisterSwaggerRoute_PublicAccess(t *testing.T) {
	app := testApp()

	registerSwaggerRoute(app, newAPI(app))

	// Unauthenticated UI load → 200 (docs are public; /v1/* still auth-gated)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/swagger/index.html", nil)
	resp, err := app.Test(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	_ = resp.Body.Close()
}

// TestRegisterSwaggerRoute_servesDocument verifies that the Swagger UI's
// document is the API's OpenAPI document with the registered operations, and
// that the document has an empty server list, which makes Try it out use the
// host the page came from.
func TestRegisterSwaggerRoute_servesDocument(t *testing.T) {
	app := testApp()
	api := newAPI(app)

	registerConfigRoute(api, testAuthMiddleware(), Options{})
	registerSwaggerRoute(app, api)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/swagger/doc.json", nil)

	resp, err := app.Test(req)
	require.NoError(t, err)

	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "application/openapi+json", resp.Header.Get("Content-Type"))

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	var spec struct {
		OpenAPI string         `json:"openapi"`
		Paths   map[string]any `json:"paths"`
		Servers []any          `json:"servers"`
	}

	require.NoError(t, json.Unmarshal(body, &spec))
	assert.Equal(t, "3.1.0", spec.OpenAPI)
	assert.Contains(t, spec.Paths, "/v1/config")
	assert.Empty(t, spec.Servers)
}
