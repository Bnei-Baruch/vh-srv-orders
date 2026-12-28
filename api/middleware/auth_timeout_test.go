package middleware

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hangingIssuer serves OIDC discovery but never answers on its JWKS endpoint
// (or, with hangDiscovery, on discovery either). It counts JWKS requests.
func hangingIssuer(t *testing.T, hangDiscovery bool) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	release := make(chan struct{})
	var keyFetches atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/openid-configuration" && !hangDiscovery {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                                server.URL,
				"jwks_uri":                              server.URL + "/keys",
				"id_token_signing_alg_values_supported": []string{"RS256"},
			})
			return
		}
		if r.URL.Path == "/keys" {
			keyFetches.Add(1)
		}
		<-release
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })

	saved := oidcRequestTimeout
	oidcRequestTimeout = 100 * time.Millisecond
	t.Cleanup(func() { oidcRequestTimeout = saved })

	return server, &keyFetches
}

// unsignedToken is a well-formed RS256 JWT for issuer with a bogus signature:
// enough to make the verifier fetch keys for its kid.
func unsignedToken(issuer string) string {
	enc := base64.RawURLEncoding
	header := enc.EncodeToString([]byte(`{"alg":"RS256","kid":"k1","typ":"JWT"}`))
	claims, _ := json.Marshal(map[string]any{"iss": issuer, "sub": "s", "exp": time.Now().Add(time.Hour).Unix()})
	return header + "." + enc.EncodeToString(claims) + "." + enc.EncodeToString([]byte("sig"))
}

// A key fetch that never returns must time out and free its slot, so the next
// Verify fetches again instead of waiting on the stuck one. The Verify context
// has no deadline, as a request's has none in production.
func TestFailoverOIDCTokenVerifier_KeyFetchThatNeverAnswersIsRetried(t *testing.T) {
	server, keyFetches := hangingIssuer(t, false)

	verifier, err := NewFailoverOIDCTokenVerifier(context.Background(), server.URL)
	require.NoError(t, err)

	token := unsignedToken(server.URL)
	verify := func() {
		start := time.Now()
		_, err := verifier.Verify(context.Background(), token)
		assert.Error(t, err)
		assert.Less(t, time.Since(start), 5*time.Second)
	}
	verify()
	require.EqualValues(t, 1, keyFetches.Load())

	// go-oidc reports a fetch's result just before it frees the slot, so a
	// Verify right behind it can still get the first fetch's error.
	for deadline := time.Now().Add(5 * time.Second); keyFetches.Load() < 2 && time.Now().Before(deadline); {
		verify()
		time.Sleep(time.Millisecond)
	}
	assert.EqualValues(t, 2, keyFetches.Load(), "a Verify after the stuck fetch timed out should fetch keys again")
}

// Discovery that never answers must fail startup, so LogFatal runs, instead of
// blocking NewFailoverOIDCTokenVerifier forever.
func TestFailoverOIDCTokenVerifier_DiscoveryThatNeverAnswersFails(t *testing.T) {
	server, _ := hangingIssuer(t, true)

	start := time.Now()
	_, err := NewFailoverOIDCTokenVerifier(context.Background(), server.URL)
	assert.Error(t, err)
	assert.Less(t, time.Since(start), 5*time.Second)

}
