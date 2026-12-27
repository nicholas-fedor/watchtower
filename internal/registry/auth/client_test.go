package auth

import (
	"bytes"
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"sync"
	"syscall"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	registryConfig "github.com/nicholas-fedor/watchtower/internal/settings/config/registry"
	"github.com/nicholas-fedor/watchtower/internal/testutil/httpstub"
)

// refusedAddr is the address of a registry that refuses every connection. The
// name is under the reserved .test domain and is never resolved.
const refusedAddr = "refused.registry.test:5000"

// refusingClient returns an HTTP client whose connections to refusedAddr fail,
// as they would to a registry that is not listening. It connects to other
// addresses directly. A closed test server is not used for this, since a
// server that another test starts in parallel can get its port.
//
// Returns:
//   - *http.Client: Client whose connections to refusedAddr fail.
func refusingClient() *http.Client {
	dialer := &net.Dialer{}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	// A proxy from the environment would receive the connection instead.
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == refusedAddr {
			return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
		}

		return dialer.DialContext(ctx, network, addr)
	}

	return &http.Client{Transport: transport}
}

// mustNewRequest creates an HTTP GET request with the test's context and fails
// the test on error.
//
// Parameters:
//   - t: Test that owns the request.
//   - url: URL to request.
//
// Returns:
//   - *http.Request: GET request for url.
func mustNewRequest(t *testing.T, url string) *http.Request {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	require.NoError(t, err)

	return req
}

// Test_registryClient_Do verifies that the registry client returns the
// server's response, and wraps the error of a request that fails.
func Test_registryClient_Do(t *testing.T) {
	t.Parallel()

	t.Run("successful request returns response", func(t *testing.T) {
		t.Parallel()

		server := httpstub.New(t)
		server.AppendHandlers(httpstub.CombineHandlers(
			httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path("/v2/")),
			httpstub.RespondWith(http.StatusOK, "", nil),
		))

		resp, err := (&registryClient{client: server.Client()}).Do(mustNewRequest(t, server.URL()+"/v2/"))
		require.NoError(t, err)

		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})

	t.Run("request failure returns error", func(t *testing.T) {
		t.Parallel()

		resp, err := (&registryClient{client: refusingClient()}).Do(mustNewRequest(t, "http://"+refusedAddr+"/v2/")) //nolint:bodyclose // The request fails, so there is no response.
		require.ErrorIs(t, err, syscall.ECONNREFUSED)
		require.ErrorIs(t, err, ErrRequestFailed)
		require.ErrorContains(t, err, "failed to execute HTTP request")
		assert.Nil(t, resp)
	})

	t.Run("request failure leaves the redirect target's query out of the error", func(t *testing.T) {
		t.Parallel()

		server := httpstub.New(t)
		server.AppendHandlers(httpstub.RespondWith(http.StatusTemporaryRedirect, "",
			http.Header{"Location": {"http://" + refusedAddr + "/blob?sig=secret"}}))

		resp, err := (&registryClient{client: refusingClient()}).Do(mustNewRequest(t, server.URL()+"/v2/")) //nolint:bodyclose // The request fails, so there is no response.
		require.ErrorIs(t, err, syscall.ECONNREFUSED)
		require.ErrorContains(t, err, "http://"+refusedAddr+"/blob")
		assert.NotContains(t, err.Error(), "sig=secret")
		assert.Nil(t, resp)
	})

	t.Run("unparseable redirect leaves the raw Location out of the error", func(t *testing.T) {
		t.Parallel()

		server := httpstub.New(t)
		server.AppendHandlers(httpstub.RespondWith(http.StatusTemporaryRedirect, "",
			http.Header{"Location": {"https://cdn.example.com/%zz?sig=secret"}}))

		resp, err := (&registryClient{client: server.Client()}).Do(mustNewRequest(t, server.URL()+"/v2/")) //nolint:bodyclose // The request fails, so there is no response.
		require.ErrorIs(t, err, errUnparseableRedirect)
		assert.NotContains(t, err.Error(), "sig=secret")
		assert.Nil(t, resp)
	})

	t.Run("canceled request keeps its cause", func(t *testing.T) {
		t.Parallel()

		server := httpstub.New(t)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL()+"/v2/", nil)
		require.NoError(t, err)

		resp, err := (&registryClient{client: server.Client()}).Do(req) //nolint:bodyclose // The request fails, so there is no response.
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, resp)
	})
}

// TestRedactURL verifies that URLs for logs and errors lose their query and
// user information, which can hold signed parameters or credentials.
func TestRedactURL(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "https://cdn.example.com/blob", RedactURL("https://cdn.example.com/blob?sig=secret&exp=1"))
	assert.Equal(t, "https://cdn.example.com/blob", RedactURL("https://user:secret@cdn.example.com/blob?sig=secret"))
	assert.Equal(t, "https://registry.example.com/v2/a", RedactURL("https://registry.example.com/v2/a"))
	assert.Equal(t, "<unparseable>", RedactURL("http://[::1"))
}

// TestCredentialsFollow verifies which URLs may receive a registry's
// credentials from a request to another URL.
func TestCredentialsFollow(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		from string
		to   string
		want bool
	}{
		{name: "same scheme and host", from: "https://registry.example.com/v2/a", to: "https://registry.example.com/b?x=1", want: true},
		{name: "host case differs", from: "https://Registry.example.com/v2/a", to: "https://registry.example.com/b", want: true},
		{name: "scheme case differs", from: "HTTPS://registry.example.com/v2/a", to: "https://registry.example.com/b", want: true},
		{name: "another host", from: "https://registry.example.com/v2/a", to: "https://cdn.example.com/b"},
		{name: "another port", from: "https://registry.example.com/v2/a", to: "https://registry.example.com:8443/b"},
		{name: "explicit default https port", from: "https://registry.example.com/v2/a", to: "https://registry.example.com:443/b", want: true},
		{name: "explicit default http port", from: "http://registry.example.com:80/v2/a", to: "http://registry.example.com/b", want: true},
		{name: "same non-default port", from: "https://registry.example.com:8443/v2/a", to: "https://REGISTRY.example.com:8443/b", want: true},
		{name: "another non-default port", from: "https://registry.example.com:8443/v2/a", to: "https://registry.example.com:9443/b"},
		{name: "ipv6 host with default port", from: "https://[::1]/v2/a", to: "https://[::1]:443/b", want: true},
		{name: "http port on https", from: "https://registry.example.com/v2/a", to: "https://registry.example.com:80/b"},
		{name: "downgrade to http", from: "https://registry.example.com/v2/a", to: "http://registry.example.com/b"},
		{name: "upgrade to https", from: "http://registry.example.com/v2/a", to: "https://registry.example.com/b", want: true},
		{name: "upgrade with explicit default ports", from: "http://registry.example.com:80/v2/a", to: "https://registry.example.com:443/b", want: true},
		{name: "upgrade on another host", from: "http://registry.example.com/v2/a", to: "https://cdn.example.com/b"},
		{name: "upgrade from a non-default port", from: "http://registry.example.com:5000/v2/a", to: "https://registry.example.com/b"},
		{name: "upgrade to a non-default port", from: "http://registry.example.com/v2/a", to: "https://registry.example.com:8443/b"},
		{name: "subdomain", from: "https://example.com/v2/a", to: "https://registry.example.com/b"},
		{name: "unparseable source", from: "http://[::1", to: "https://registry.example.com/b"},
		{name: "unparseable target", from: "https://registry.example.com/v2/a", to: "http://[::1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, CredentialsFollow(tt.from, tt.to))
		})
	}
}

// Test_configureTLS verifies that configureTLS applies the minimum TLS version
// from the settings, and falls back to TLS 1.2 with a warning for a version it
// does not accept.
func Test_configureTLS(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		tlsConfig      *tls.Config
		minVersion     string
		wantMin        uint16
		wantWarnSubstr string
	}{
		{
			name: "existing config retains min version when no override configured",
			tlsConfig: &tls.Config{
				MinVersion: tls.VersionTLS10,
			},
			minVersion: "",
			wantMin:    tls.VersionTLS10,
		},
		{
			name: "valid override sets min version to TLS 1.2",
			tlsConfig: &tls.Config{
				MinVersion: tls.VersionTLS10,
			},
			minVersion: "TLS1.2",
			wantMin:    tls.VersionTLS12,
		},
		{
			name: "invalid override defaults to TLS 1.2 and warns",
			tlsConfig: &tls.Config{
				MinVersion: tls.VersionTLS10,
			},
			minVersion:     "TLS1.0",
			wantMin:        tls.VersionTLS12,
			wantWarnSubstr: "Invalid WATCHTOWER_REGISTRY_TLS_MIN_VERSION",
		},
		{
			name: "unknown override lowers a higher version to TLS 1.2 and warns",
			tlsConfig: &tls.Config{
				MinVersion: tls.VersionTLS13,
			},
			minVersion:     "TLS9.9",
			wantMin:        tls.VersionTLS12,
			wantWarnSubstr: "Invalid WATCHTOWER_REGISTRY_TLS_MIN_VERSION",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var logBuf bytes.Buffer

			log := zerolog.New(&logBuf).Level(zerolog.WarnLevel)

			configureTLS(&log, tt.tlsConfig, registryConfig.Registry{TLSMinVersion: tt.minVersion})

			if tt.tlsConfig != nil {
				assert.Equal(t, tt.wantMin, tt.tlsConfig.MinVersion)
			}

			if tt.wantWarnSubstr != "" {
				assert.Contains(t, logBuf.String(), tt.wantWarnSubstr)
			} else {
				assert.Empty(t, logBuf.String())
			}
		})
	}
}

// Test_configureTLS_TLSSkip verifies that configureTLS disables certificate
// verification only when the settings skip TLS verification.
func Test_configureTLS_TLSSkip(t *testing.T) {
	t.Parallel()

	t.Run("enabled with non-nil logger emits debug", func(t *testing.T) {
		t.Parallel()

		var logBuf bytes.Buffer

		log := zerolog.New(&logBuf).Level(zerolog.DebugLevel)
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}

		configureTLS(&log, tlsConfig, registryConfig.Registry{TLSSkip: true})

		assert.True(t, tlsConfig.InsecureSkipVerify)
		assert.Contains(t, logBuf.String(), "TLS certificate verification disabled via WATCHTOWER_REGISTRY_TLS_SKIP")
	})

	t.Run("enabled with nil logger does not panic", func(t *testing.T) {
		t.Parallel()

		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}

		assert.NotPanics(t, func() {
			configureTLS(nil, tlsConfig, registryConfig.Registry{TLSSkip: true})
		})
		assert.True(t, tlsConfig.InsecureSkipVerify)
	})

	t.Run("disabled leaves verification enabled", func(t *testing.T) {
		t.Parallel()

		var logBuf bytes.Buffer

		log := zerolog.New(&logBuf).Level(zerolog.DebugLevel)
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}

		configureTLS(&log, tlsConfig, registryConfig.Registry{})

		assert.False(t, tlsConfig.InsecureSkipVerify)
		assert.NotContains(t, logBuf.String(), "TLS certificate verification disabled")
	})
}

// Test_buildRegistryTransport verifies that the registry transport uses the
// TLS configuration it is given.
func Test_buildRegistryTransport(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		tlsConfig *tls.Config
		wantNil   bool
	}{
		{
			name:      "returns non-nil transport with nil TLS config",
			tlsConfig: nil,
			wantNil:   false,
		},
		{
			name: "returns non-nil transport with TLS config",
			tlsConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
			},
			wantNil: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := buildRegistryTransport(tt.tlsConfig)
			if tt.wantNil {
				assert.Nil(t, got)

				return
			}

			require.NotNil(t, got)

			if tt.tlsConfig != nil {
				assert.NotNil(t, got.TLSClientConfig)
			}
		})
	}
}

// Test_buildRegistryClient verifies that the registry client has a transport
// for any TLS configuration.
func Test_buildRegistryClient(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		tlsConfig *tls.Config
		wantNil   bool
	}{
		{
			name:      "returns non-nil client with nil TLS config",
			tlsConfig: nil,
			wantNil:   false,
		},
		{
			name: "returns non-nil client with TLS config",
			tlsConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
			},
			wantNil: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := buildRegistryClient(tt.tlsConfig)
			if tt.wantNil {
				assert.Nil(t, got)

				return
			}

			require.NotNil(t, got)
			assert.NotNil(t, got.Transport)
		})
	}
}

// roundTripFunc answers requests without a network.
type roundTripFunc func(*http.Request) (*http.Response, error)

// RoundTrip calls the function.
//
// Parameters:
//   - req: The request to answer.
//
// Returns:
//   - *http.Response: The function's response.
//   - error: The function's error.
func (r roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return r(req)
}

// Test_buildRegistryClient_redirectCredentials verifies that the client follows
// redirects and that the credentials stop at the first one that leaves the
// registry.
func Test_buildRegistryClient_redirectCredentials(t *testing.T) {
	t.Parallel()

	const credentials = "Bearer token"

	tests := []struct {
		name string
		// urls are the first request's URL and each redirect's target.
		urls []string
		// want is the Authorization header that each URL receives.
		want []string
	}{
		{
			name: "same origin",
			urls: []string{"https://registry.test/v2/", "https://registry.test:443/a", "https://registry.test/b"},
			want: []string{credentials, credentials, credentials},
		},
		{
			name: "upgrade to https",
			urls: []string{"http://registry.test/v2/", "https://registry.test/v2/", "https://registry.test/a"},
			want: []string{credentials, credentials, credentials},
		},
		{
			name: "downgrade to http",
			urls: []string{"https://registry.test/v2/", "http://registry.test/v2/"},
			want: []string{credentials, ""},
		},
		{
			name: "another port",
			urls: []string{"https://registry.test/v2/", "https://registry.test:8443/v2/"},
			want: []string{credentials, ""},
		},
		{
			name: "subdomain",
			urls: []string{"https://registry.test/v2/", "https://cdn.registry.test/v2/"},
			want: []string{credentials, ""},
		},
		{
			name: "another host",
			urls: []string{"https://registry.test/v2/", "https://cdn.test/v2/"},
			want: []string{credentials, ""},
		},
		{
			name: "back to the registry",
			urls: []string{"https://registry.test/v2/", "https://registry.test:8443/a", "https://registry.test/b"},
			want: []string{credentials, "", ""},
		},
		{
			// The HTTP client sends a URL's user information as Basic credentials.
			name: "user information in a redirect",
			urls: []string{"https://registry.test/v2/", "https://user:pass@registry.test:8443/a", "https://registry.test:8443/b"},
			want: []string{credentials, "Basic dXNlcjpwYXNz", ""},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var urls, got []string

			client := buildRegistryClient(nil)
			client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				urls = append(urls, req.URL.String())
				got = append(got, req.Header.Get("Authorization"))

				resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody, Request: req}
				if len(urls) < len(tt.urls) {
					resp.StatusCode = http.StatusTemporaryRedirect
					resp.Header.Set("Location", tt.urls[len(urls)])
				}

				return resp, nil
			})

			req := mustNewRequest(t, tt.urls[0])
			req.Header.Set("Authorization", credentials)

			resp, err := client.Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())

			assert.Equal(t, tt.urls, urls)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestNewAuthClient verifies that NewAuthClient shares one client between calls
// with the same TLS settings, and builds each client from the settings it is
// given rather than from those of an earlier call, including when it is called
// concurrently.
func TestNewAuthClient(t *testing.T) {
	t.Parallel()

	transportTLS := func(t *testing.T, client Client) *tls.Config {
		t.Helper()

		registry, ok := client.(*registryClient)
		require.True(t, ok, "unexpected client type %T", client)

		transport, ok := registry.client.Transport.(*http.Transport)
		require.True(t, ok, "unexpected transport type %T", registry.client.Transport)
		require.NotNil(t, transport.TLSClientConfig)

		return transport.TLSClientConfig
	}

	t.Run("same settings share a client", func(t *testing.T) {
		t.Parallel()

		settings := registryConfig.Registry{TLSMinVersion: "TLS1.2"}

		first := NewAuthClient(nil, settings)
		second := NewAuthClient(nil, settings)

		assert.Same(t, first, second)
	})

	t.Run("each client follows its settings", func(t *testing.T) {
		t.Parallel()

		verified := transportTLS(t, NewAuthClient(nil, registryConfig.Registry{}))
		skipped := transportTLS(t, NewAuthClient(nil, registryConfig.Registry{TLSSkip: true}))
		strict := transportTLS(t, NewAuthClient(nil, registryConfig.Registry{TLSMinVersion: "TLS1.3"}))

		assert.False(t, verified.InsecureSkipVerify)
		assert.Equal(t, uint16(tls.VersionTLS12), verified.MinVersion)
		assert.True(t, skipped.InsecureSkipVerify)
		assert.Equal(t, uint16(tls.VersionTLS13), strict.MinVersion)
	})

	t.Run("settings that resolve to the same TLS version share a client", func(t *testing.T) {
		t.Parallel()

		tls12 := NewAuthClient(nil, registryConfig.Registry{})

		for _, name := range []string{"TLS1.2", "tls1.2", "TLS9.9"} {
			assert.Same(t, tls12, NewAuthClient(nil, registryConfig.Registry{TLSMinVersion: name}), name)
		}

		tls13 := NewAuthClient(nil, registryConfig.Registry{TLSMinVersion: "TLS1.3"})

		assert.Same(t, tls13, NewAuthClient(nil, registryConfig.Registry{TLSMinVersion: "tls1.3"}))
		assert.NotSame(t, tls12, tls13)
	})

	t.Run("cooldown platform shares the TLS client", func(t *testing.T) {
		t.Parallel()

		platform := registryConfig.Registry{CooldownPlatform: registryConfig.Platform{OS: "windows"}}

		assert.Same(t, NewAuthClient(nil, registryConfig.Registry{}), NewAuthClient(nil, platform))
	})

	t.Run("concurrent calls share a client", func(t *testing.T) {
		t.Parallel()

		const callers = 100

		clients := make([]Client, callers)

		var wg sync.WaitGroup

		for i := range callers {
			wg.Go(func() {
				clients[i] = NewAuthClient(nil, registryConfig.Registry{})
			})
		}

		wg.Wait()

		for i := 1; i < callers; i++ {
			assert.Same(t, clients[0], clients[i])
		}
	})

	t.Run("shared client makes requests", func(t *testing.T) {
		t.Parallel()

		server := httpstub.New(t)
		server.AppendHandlers(httpstub.CombineHandlers(
			httpstub.VerifyRequest(t, http.MethodGet, httpstub.Path("/get")),
			httpstub.RespondWith(http.StatusOK, "", nil),
		))

		resp, err := NewAuthClient(nil, registryConfig.Registry{}).Do(mustNewRequest(t, server.URL()+"/get"))
		require.NoError(t, err)

		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})
}

// TestScheme verifies that registry requests use plain HTTP only when the
// settings skip TLS verification.
func TestScheme(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "https", Scheme(registryConfig.Registry{}))
	assert.Equal(t, "http", Scheme(registryConfig.Registry{TLSSkip: true}))
}
